package session

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"

	acpclient "github.com/agent-guide/agent-gateway/pkg/acp/client"
	acptransport "github.com/agent-guide/agent-gateway/pkg/acp/transport"
	"go.uber.org/zap"
)

type instance struct {
	cfg          Config
	cwd          string
	clientScope  string
	capabilities SessionCapabilities
	model        string
	agent        acpclient.Agent
	t            acptransport.Transport

	// sessionID is the ACP wire ID. The pool tracks ownership separately.
	sessionID string
	closed    atomic.Bool
	closeOnce sync.Once

	meta           sessionMetaCache
	metaUnsub      func() error
	notifyObserver func(string, json.RawMessage)

	// permissions is the manager-level broker for interactive permission
	// requests; turnEmit is the active turn's event sink (set for the duration
	// of a prompt so the permission handler can reach the turn client).
	permissions *permissionBroker
	emitMu      sync.Mutex
	turnEmit    EventSink
	turnContext context.Context
}

func (i *instance) setPermissionTurn(ctx context.Context, emit EventSink) {
	i.emitMu.Lock()
	i.turnContext = ctx
	i.turnEmit = emit
	i.emitMu.Unlock()
}

func (i *instance) permissionTurn() (context.Context, EventSink) {
	i.emitMu.Lock()
	defer i.emitMu.Unlock()
	return i.turnContext, i.turnEmit
}

func newInstance(ctx context.Context, cfg Config, req TurnRequest, permissions *permissionBroker, observe func(SessionCapabilities), observeNotify func(string, json.RawMessage)) (ready *instance, err error) {
	cwd := strings.TrimSpace(req.CWD)
	if cwd == "" {
		cwd = cfg.CWD
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = cfg.DefaultModel
	}
	agent, err := cfg.newAgent(cwd)
	if err != nil {
		return nil, err
	}
	inst := &instance{
		cfg: cfg, cwd: cwd, clientScope: req.ClientScope, model: model,
		sessionID: strings.TrimSpace(req.SessionID), agent: agent, permissions: permissions,
	}
	opened := diagnosticPhase(ctx, "process open")
	inst.t, err = agent.Open(ctx, acptransport.Handlers{Permission: inst.permissionFunc()})
	// Setup owns the process until the instance is handed to the pool. This
	// runs before the caller releases its reservation, even on a panic.
	defer func() {
		if ready == nil {
			inst.close()
		}
	}()
	opened(err)
	if err != nil {
		return nil, err
	}
	inst.notifyObserver = observeNotify
	// Subscribe for the whole instance lifetime so state pushed outside a turn
	// is not lost — the real opencode binary pushes available_commands_update
	// right after session/new, before any prompt.
	metaCh, _, metaUnsub := inst.t.Updates(64)
	inst.metaUnsub = metaUnsub
	// A loaded session already has its wire ID. Drain its replay immediately.
	// For session/new, buffer early notifications until the ID is known.
	loading := inst.sessionID != "" && !req.FreshSession
	if loading {
		go inst.consumeMetadata(metaCh)
	}
	// Bound the setup handshake so a wedged agent does not hang the turn until
	// the client disconnects. Streaming (prompt) is intentionally not bounded.
	setupCtx, cancel := context.WithTimeout(ctx, initializeTimeout)
	defer cancel()
	initialized := diagnosticPhase(ctx, "initialize session")
	if err := inst.initialize(setupCtx, req.FreshSession, observe); err != nil {
		initialized(err)
		return nil, err
	}
	if !loading {
		go inst.consumeMetadata(metaCh)
	}
	initialized(nil)
	diagnostic(ctx, "session ready", zap.String("session_id", inst.sessionID))
	return inst, nil
}

// observedTransport is a narrow wire tap used by native-agent acceptance
// tests. The observer runs only after the JSON-RPC notification was written to
// the real transport, so tests can assert the session/cancel frame itself.
type observedTransport struct {
	acptransport.Transport
	notify func(string, json.RawMessage)
}

func (t observedTransport) Notify(ctx context.Context, method string, params any) error {
	if err := t.Transport.Notify(ctx, method, params); err != nil {
		return err
	}
	raw, _ := json.Marshal(params)
	t.notify(method, raw)
	return nil
}

func (i *instance) cancel(ctx context.Context) error {
	if i == nil || i.t == nil || i.sessionID == "" {
		return ErrRunNotReady
	}
	t := i.t
	if i.notifyObserver != nil {
		t = observedTransport{Transport: t, notify: i.notifyObserver}
	}
	return i.agent.Cancel(ctx, t, i.sessionID)
}

func (i *instance) close() {
	if i == nil || i.t == nil {
		return
	}
	// A concurrent pool eviction must wait for a prompt's teardown too.
	i.closeOnce.Do(func() {
		i.closed.Store(true)
		if i.metaUnsub != nil {
			_ = i.metaUnsub()
		}
		_ = i.t.Close()
	})
}

func (i *instance) alive() bool {
	return i != nil && i.t != nil && !i.closed.Load() && i.t.Alive()
}

// lockedEventSink serializes writes to a turn's event sink: during an
// interactive permission wait the permission handler emits from the transport
// goroutine concurrently with the prompt loop. Closing waits for in-flight
// delivery and fences callbacks that already captured the old sink.
func lockedEventSink(emit EventSink) (EventSink, func()) {
	if emit == nil {
		return nil, func() {}
	}
	var mu sync.Mutex
	return func(ev TurnEvent) error {
			mu.Lock()
			defer mu.Unlock()
			if emit == nil {
				return context.Canceled
			}
			return emit(ev)
		}, func() {
			mu.Lock()
			emit = nil
			mu.Unlock()
		}
}
