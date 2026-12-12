package builtin

import (
	"context"
	"fmt"
	"time"

	"github.com/cloudwego/eino/adk"

	"github.com/agent-guide/agent-gateway/pkg/agent"
)

func (h *Host) connectorVersion(a agent.Agent) string {
	if source, ok := h.tools.(interface{ GenerationVector([]string) string }); ok {
		return source.GenerationVector(a.Resources.ConnectorIDs)
	}
	return ""
}

type buildKey struct {
	id         string
	version    DefinitionVersion
	connectors string
}

// Closing done publishes err to current waiters only. Subsequent callers
// can immediately rebuild after a failed discovery or dependency lookup.
type graphBuild struct {
	done chan struct{}
	err  error
}

// A cold graph has a single builder. A waiting request can time out on its
// own or take over if the previous builder lost its request context.
func (h *Host) entry(ctx context.Context, a agent.Agent, version DefinitionVersion) (*hostEntry, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := buildKey{a.ID, version, h.connectorVersion(a)}
		h.mu.Lock()
		if h.closed || h.tracked && h.versions[a.ID] != version {
			h.mu.Unlock()
			return nil, fmt.Errorf("%w: builtin definition retired", ErrInvalidRequest)
		}
		if e := h.entries[a.ID]; e != nil && e.version == version && e.connectorVersion == key.connectors {
			h.mu.Unlock()
			return e, nil
		}
		build := h.builds[key]
		if build == nil {
			build = &graphBuild{done: make(chan struct{})}
			h.builds[key] = build
			h.mu.Unlock()
			return h.buildEntry(ctx, a, key, build)
		}
		h.mu.Unlock()
		select {
		case <-build.done:
			if build.err != nil {
				return nil, build.err
			}
			// Recheck the published graph and current Connector generation.
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (h *Host) buildEntry(ctx context.Context, a agent.Agent, key buildKey, build *graphBuild) (_ *hostEntry, err error) {
	defer func() {
		h.mu.Lock()
		if cause := ctx.Err(); cause == nil {
			build.err = err
		} else if err != nil {
			// Discovery may return an opaque transport error on timeout.
			// Only the builder inherits its cancellation, never its waiters.
			err = cause
		}
		delete(h.builds, key)
		close(build.done)
		h.mu.Unlock()
	}()
	def := a.Runtime.Builtin
	root, err := h.buildNode(ctx, a.ID, rootSpec(a), &def.Model, def, true)
	if err != nil {
		return nil, fmt.Errorf("materialize builtin agent %q: %w", a.ID, err)
	}
	kind := def.Topology.Kind
	if kind == "" {
		kind = agent.TopologyKindSingle
	}
	entry := &hostEntry{
		version:          key.version,
		connectorVersion: key.connectors,
		topologyKind:     kind,
		buildAt:          time.Now().UTC(),
		bufferDeltas:     usesRetry(&def.Model, &def.Topology),
		runner:           adk.NewRunner(ctx, adk.RunnerConfig{Agent: root, EnableStreaming: true, CheckPointStore: h.checkpoints}),
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.closed || h.tracked && h.versions[a.ID] != key.version || h.connectorVersion(a) != key.connectors {
		return nil, fmt.Errorf("%w: definition changed during materialization", ErrInvalidRequest)
	}
	h.entries[a.ID] = entry
	return entry, nil
}
