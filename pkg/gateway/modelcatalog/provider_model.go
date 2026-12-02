package modelcatalog

import (
	"context"
	"fmt"
	"sort"

	"github.com/agent-guide/agent-gateway/pkg/configmgr"
)

type ProviderModelFilter struct {
	ProviderID string
}

func (c *Catalog) ListProviderModels(_ context.Context, filter ProviderModelFilter) ([]ProviderModel, error) {
	c.mu.RLock()
	items := make([]ProviderModel, 0, len(c.models))
	for _, m := range c.models {
		if filter.ProviderID == "" || m.ProviderID == filter.ProviderID {
			items = append(items, cloneProviderModel(m))
		}
	}
	c.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool {
		if items[i].ProviderID != items[j].ProviderID {
			return items[i].ProviderID < items[j].ProviderID
		}
		return items[i].UpstreamModel < items[j].UpstreamModel
	})
	return items, nil
}

func (c *Catalog) GetProviderModel(_ context.Context, providerID string, upstreamModel string) (*ProviderModel, bool, error) {
	c.mu.RLock()
	managed, ok := c.models[[2]string{providerID, upstreamModel}]
	c.mu.RUnlock()
	if !ok {
		return nil, false, nil
	}
	model := cloneProviderModel(managed)
	return &model, true, nil
}

func (c *Catalog) GetResolvedProviderModel(_ context.Context, providerID string, upstreamModel string) (*ResolvedProviderModel, bool, error) {
	c.mu.RLock()
	managed, ok := c.models[[2]string{providerID, upstreamModel}]
	snapshot, discovered := c.snapshots[providerID].models[upstreamModel]
	c.mu.RUnlock()
	if !ok && !discovered {
		return nil, false, nil
	}
	if !ok {
		managed = ProviderModel{ProviderID: providerID, UpstreamModel: upstreamModel, Enabled: true, ReadOnly: true}
	}
	resolved := ResolvedProviderModel{ProviderModel: cloneProviderModel(managed)}
	if discovered {
		resolved.Snapshot = &snapshot
		resolved.Capabilities = snapshot.Capabilities
	}
	if managed.CapabilityOverrides != nil {
		resolved.Capabilities = *managed.CapabilityOverrides
	}
	return &resolved, true, nil
}

func (c *Catalog) CreateProviderModel(ctx context.Context, model ProviderModel) error {
	return c.writeProviderModel(ctx, configmgr.MutationCreate, model)
}

func (c *Catalog) UpdateProviderModel(ctx context.Context, model ProviderModel) error {
	return c.writeProviderModel(ctx, configmgr.MutationUpdate, model)
}

func (c *Catalog) writeProviderModel(ctx context.Context, action configmgr.MutationAction, model ProviderModel) error {
	model = cloneProviderModel(model)
	model.Normalize()
	if err := model.Validate(); err != nil {
		return err
	}
	key := [2]string{model.ProviderID, model.UpstreamModel}
	if _, ok := c.staticProviderModels[key]; ok {
		return ErrStaticModelReadOnly
	}
	model.ReadOnly = false
	return configmgr.GuardMutation(c.guard, ctx, action, model.ProviderID, &model, func(ctx context.Context) error {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		if c.store == nil {
			return fmt.Errorf("model store is not configured")
		}
		write := c.store.Create
		if action == configmgr.MutationUpdate {
			write = c.store.Update
		}
		if err := write(ctx, &model); err != nil {
			return err
		}

		c.mu.Lock()
		c.models[key] = cloneProviderModel(model)
		c.mu.Unlock()
		return nil
	})
}

func (c *Catalog) DeleteProviderModel(ctx context.Context, providerID string, upstreamModel string) error {
	if _, ok := c.staticProviderModels[[2]string{providerID, upstreamModel}]; ok {
		return ErrStaticModelReadOnly
	}
	return configmgr.GuardMutation(c.guard, ctx, configmgr.MutationDelete, providerID, &ProviderModel{ProviderID: providerID, UpstreamModel: upstreamModel}, func(ctx context.Context) error { return c.deleteProviderModel(ctx, providerID, upstreamModel) })
}

func (c *Catalog) deleteProviderModel(ctx context.Context, providerID string, upstreamModel string) error {
	if c.store == nil {
		return fmt.Errorf("model store is not configured")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.store.Delete(ctx, providerID, upstreamModel); err != nil {
		return err
	}
	c.mu.Lock()
	delete(c.models, [2]string{providerID, upstreamModel})
	c.mu.Unlock()
	return nil
}

func (c *Catalog) loadProviderModels(ctx context.Context) ([]ProviderModel, error) {
	if c.store == nil {
		return nil, nil
	}
	items, err := c.store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ProviderModel, 0, len(items))
	for _, item := range items {
		model, ok := item.(*ProviderModel)
		if !ok || model == nil {
			return nil, fmt.Errorf("unexpected provider model type %T", item)
		}
		copy := cloneProviderModel(*model)
		copy.ReadOnly = false
		copy.Normalize()
		if err := copy.Validate(); err != nil {
			return nil, err
		}
		out = append(out, copy)
	}
	return out, nil
}

// RetireProviderModels removes published policies and queued discovery work
// for a Provider after its deletion is committed.
func (c *Catalog) RetireProviderModels(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.discovery.watched, id)
	delete(c.discovery.pending, id)
	for key := range c.models {
		if key[0] == id {
			delete(c.models, key)
		}
	}
}

func cloneProviderModel(m ProviderModel) ProviderModel {
	if m.CapabilityOverrides != nil {
		v := *m.CapabilityOverrides
		m.CapabilityOverrides = &v
	}
	return m
}
