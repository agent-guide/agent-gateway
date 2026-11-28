package gateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	"github.com/agent-guide/agent-gateway/pkg/agent"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/configstore/schema"
)

var (
	ErrACPLauncherUnavailable = errors.New("ACP launcher store is unavailable")
	ErrInvalidACPLauncher     = errors.New("invalid ACP launcher")
)

type acpLauncherRegistry struct {
	store configstore.ConfigStore
	mu    sync.RWMutex // inventory readers
	// Publications also hold the Agent mutation lock, shared by Agent validation.
	byName launcher.Launchers
}

func loadACPLaunchers(ctx context.Context, backend configstore.ConfigStoreBackend) (*acpLauncherRegistry, error) {
	registry := &acpLauncherRegistry{byName: launcher.DefaultLaunchers()}
	if backend == nil {
		return registry, nil
	}
	store, err := backend.Get(schema.StoreACPLaunchers)
	if errors.Is(err, configstore.ErrUnknownStoreName) {
		return registry, nil
	}
	if err != nil {
		return nil, err
	}
	registry.store = store
	if store == nil {
		return registry, nil
	}
	records, err := store.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w; inspect stored launchers with scripts/repair-architecture-config", err)
	}
	for _, record := range records {
		def, ok := record.(launcher.Definition)
		if !ok {
			return nil, fmt.Errorf("unexpected launcher record type %T", record)
		}
		if err := def.ValidateCustom(); err != nil {
			return nil, fmt.Errorf("ACP launcher %q: %w; use scripts/repair-architecture-config", def.ID, err)
		}
		if _, exists := registry.byName[def.ID]; exists {
			return nil, fmt.Errorf("duplicate stored ACP launcher %q", def.ID)
		}
		// List exposes decoded definitions. Confirm that each is also
		// addressable by the key used for online launcher updates.
		stored, err := readACPLauncher(ctx, store, def.ID)
		if err != nil {
			return nil, fmt.Errorf("verify stored ACP launcher %q: %w; use scripts/repair-architecture-config", def.ID, err)
		}
		if !sameLaunchSettings(stored.Launcher, def.Launcher) {
			return nil, fmt.Errorf("stored ACP launcher %q does not match its listed definition; use scripts/repair-architecture-config", def.ID)
		}
		registry.byName[def.ID] = def.Launcher
	}
	return registry, nil
}

// ListACPLaunchers returns the published built-in and custom launchers in ID order.
func (g *AgentGateway) ListACPLaunchers() []launcher.Definition {
	g.mu.RLock()
	registry := g.acpLaunchers
	g.mu.RUnlock()
	if registry == nil {
		return []launcher.Definition{}
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	items := make([]launcher.Definition, 0, len(registry.byName))
	for _, name := range slices.Sorted(maps.Keys(registry.byName)) {
		settings := registry.byName[name]
		settings.Args = slices.Clone(settings.Args)
		items = append(items, launcher.Definition{ID: name, Launcher: settings})
	}
	return items
}

// SetACPLauncher creates or updates one custom launcher and publishes its
// effective configuration for Agents before returning.
func (g *AgentGateway) SetACPLauncher(ctx context.Context, def launcher.Definition) (string, error) {
	def.Normalize()
	if err := def.ValidateCustom(); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidACPLauncher, err)
	}
	def.Args = slices.Clone(def.Args)
	g.mu.RLock()
	registry, agents, backends := g.acpLaunchers, g.agentManager, g.backends
	g.mu.RUnlock()
	if registry == nil || agents == nil || backends == nil {
		return "", ErrACPLauncherUnavailable
	}
	transactional, ok := registry.store.(configstore.TransactionalStore)
	if !ok {
		return "", ErrACPLauncherUnavailable
	}

	var action string
	err := agents.WithDefinitionSnapshot(ctx, func(definitions []agent.Agent) error {
		var err error
		action, err = persistACPLauncher(ctx, transactional, def)
		effective := &def
		if err != nil {
			if action == "" || action == "skip" {
				return err
			}
			// The write and in-transaction verification succeeded, but commit
			// was unconfirmed. Reconcile from storage without replaying the write.
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			observed, readErr := readACPLauncher(readCtx, registry.store, def.ID)
			switch {
			case readErr == nil:
				effective = &observed
				if sameLaunchSettings(observed.Launcher, def.Launcher) {
					err = nil
				}
			case errors.Is(readErr, configstore.ErrNotFound):
				effective = nil
			default:
				// No verified settings are available. Fence the affected Agents
				// until a later set verifies the authoritative record.
				effective = nil
				err = errors.Join(err, readErr)
			}
		}
		published, exists := registry.byName[def.ID]
		if (effective == nil && !exists) || (effective != nil && exists && sameLaunchSettings(published, effective.Launcher)) {
			return err
		}
		next := maps.Clone(registry.byName)
		if effective == nil {
			delete(next, def.ID)
		} else {
			next[def.ID] = effective.Launcher
		}
		commit := backends.PrepareACPLaunchers(ctx, definitions, next)
		registry.mu.Lock()
		cleanup := commit()
		registry.byName = next
		registry.mu.Unlock()
		if cleanup != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			cleanup(cleanupCtx)
		}
		return err
	})
	return action, err
}

func persistACPLauncher(ctx context.Context, store configstore.TransactionalStore, def launcher.Definition) (string, error) {
	var action string
	err := store.Transaction(ctx, func(tx configstore.ConfigStore) error {
		current, err := readACPLauncher(ctx, tx, def.ID)
		var writeAction string
		switch {
		case errors.Is(err, configstore.ErrNotFound):
			writeAction = "create"
			err = tx.Create(ctx, def)
		case err != nil:
			return err
		case sameLaunchSettings(current.Launcher, def.Launcher):
			action = "skip"
			return nil
		default:
			writeAction = "update"
			err = tx.Update(ctx, def)
		}
		if err != nil {
			return err
		}
		stored, err := readACPLauncher(ctx, tx, def.ID)
		if err != nil {
			return err
		}
		if !sameLaunchSettings(stored.Launcher, def.Launcher) {
			return fmt.Errorf("persisted ACP launcher %q does not match the requested definition", def.ID)
		}
		action = writeAction
		return nil
	})
	return action, err
}

func readACPLauncher(ctx context.Context, store configstore.ConfigStore, id string) (launcher.Definition, error) {
	item, err := store.Get(ctx, id)
	if err != nil {
		return launcher.Definition{}, err
	}
	def, ok := item.(launcher.Definition)
	if !ok || def.ID != id {
		return launcher.Definition{}, fmt.Errorf("unexpected stored ACP launcher %q", id)
	}
	return def, def.ValidateCustom()
}

func sameLaunchSettings(a, b launcher.Launcher) bool {
	return a.Command == b.Command && a.CWDFlag == b.CWDFlag && slices.Equal(a.Args, b.Args)
}
