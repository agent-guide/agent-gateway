package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/agent-guide/agent-gateway/pkg/agent"
)

// DefinitionVersion includes the canonical definition because timestamps
// alone may collide on coarse-resolution stores.
type DefinitionVersion struct{ definition, runtime [sha256.Size]byte }

func Version(a agent.Agent) DefinitionVersion {
	raw, err := json.Marshal(a)
	if err != nil {
		return DefinitionVersion{}
	}
	runtime, _ := json.Marshal(a.Runtime)
	return DefinitionVersion{sha256.Sum256(raw), sha256.Sum256(runtime)}
}

// PrepareDefinitions retires caches in the existing Agent definition lifecycle.
// Immutable graphs retained by already-running turns remain ordinary GC objects.
func (h *Host) PrepareDefinitions(_ context.Context, agents []agent.Agent) agent.DefinitionCommit {
	next := map[string]DefinitionVersion{}
	for _, a := range agents {
		if !a.Disabled && a.Runtime.Type == agent.RuntimeTypeBuiltin {
			next[a.ID] = Version(a)
		}
	}
	return func() agent.DefinitionCleanup {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return nil
		}
		var removed []string
		var cleanups []agent.DefinitionCleanup
		for id, old := range h.versions {
			v, ok := next[id]
			if h.retireDefinition != nil && (!ok || old != v) {
				if cleanup := h.retireDefinition(id, !ok); cleanup != nil {
					cleanups = append(cleanups, cleanup)
				}
			}
			if !ok || v.runtime != old.runtime {
				removed = append(removed, id)
			}
		}
		for id, entry := range h.entries {
			v, ok := next[id]
			if !ok || v != entry.version {
				delete(h.entries, id)
			}
		}
		// Claim exact old continuations before publication. Delayed cleanup from an
		// earlier update must never remove permissions created by later definitions.
		var retired []*pendingPermission
		h.permissions.mu.Lock()
		for request, p := range h.permissions.byRequest {
			v, ok := next[p.agentID]
			if !ok || p.version != v {
				retired = append(retired, p)
				delete(h.permissions.byRequest, request)
			}
		}
		h.permissions.mu.Unlock()
		h.sessions.mu.Lock()
		for _, p := range retired {
			h.sessions.unpinLocked(p)
		}
		for _, id := range removed {
			delete(h.sessions.agents, id)
		}
		h.sessions.mu.Unlock()
		h.versions = next
		h.tracked = true
		h.mu.Unlock()
		return func(ctx context.Context) {
			for _, cleanup := range cleanups {
				cleanup(ctx)
			}
			for _, p := range retired {
				_ = h.checkpoints.Delete(context.Background(), p.checkpointID)
				h.recordPermissionExpiry(p)
			}
		}
	}
}

func (h *Host) CloseContext(ctx context.Context) error {
	if h == nil {
		return nil
	}
	h.closeOnce.Do(func() {
		h.mu.Lock()
		h.closed = true
		h.cancel()
		h.entries = map[string]*hostEntry{}
		h.mu.Unlock()
		go func() {
			h.work.Wait()
			h.permissions.mu.Lock()
			h.permissions.byRequest = map[string]*pendingPermission{}
			h.permissions.mu.Unlock()
			h.checkpoints.mu.Lock()
			h.checkpoints.data = map[string][]byte{}
			h.checkpoints.mu.Unlock()
			h.sessions.mu.Lock()
			h.sessions.agents = map[string]map[string]*session{}
			h.sessions.mu.Unlock()
			close(h.closeDone)
		}()
	})
	select {
	case <-h.closeDone:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("builtin shutdown: %w", ctx.Err())
	}
}

// GuardContinuation registers bounded permission state atomically with definition
// retirement. The callback must perform only in-memory work.
func (h *Host) GuardContinuation(agentID, requestID, token string, register func() error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.permissions.mu.Lock()
	p := h.permissions.byRequest[requestID]
	if h.closed || token == "" || p == nil || p.agentID != agentID ||
		p.brokerToken != "" || (h.tracked && h.versions[agentID] != p.version) {
		h.permissions.mu.Unlock()
		return fmt.Errorf("%w: builtin permission unavailable", ErrInvalidRequest)
	}
	p.brokerToken = token
	h.permissions.mu.Unlock()
	return register()
}
