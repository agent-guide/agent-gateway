package modelcatalog

import (
	"context"
	"fmt"
	"sync"

	"github.com/agent-guide/agent-gateway/pkg/configmgr"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"go.uber.org/zap"
)

type providerResolver interface {
	ResolveProvider(ctx context.Context, providerID string) (provider.Provider, error)
}

// Catalog manages model configuration and provider discovery snapshots.
type Catalog struct {
	staticProviderModels map[[2]string]ProviderModel
	staticLogicalModels  map[string]LogicalModel
	validateGeneration   func(context.Context, []ProviderModel, []LogicalModel) error
	mu                   sync.RWMutex
	writeMu              sync.Mutex
	models               map[[2]string]ProviderModel
	logicalModels        map[string]LogicalModel
	logicalStore         configstore.ConfigStore
	logicalGuard         configmgr.MutationGuard[LogicalModel]

	store       configstore.ConfigStore
	providerMgr providerResolver
	snapshots   map[string]providerDiscovery
	epochs      map[string]uint64
	discovery   discoveryQueue
	logger      *zap.Logger
	guard       configmgr.MutationGuard[ProviderModel]
}

// Options supplies the stores, static definitions and control-plane hooks.
type Options struct {
	ProviderModelStore configstore.ConfigStore
	LogicalModelStore  configstore.ConfigStore
	StaticModels       StaticModels
	ProviderModelGuard configmgr.MutationGuard[ProviderModel]
	LogicalModelGuard  configmgr.MutationGuard[LogicalModel]
	ValidateGeneration func(context.Context, []ProviderModel, []LogicalModel) error
}

// StaticModels holds the read-only model definitions supplied at startup.
type StaticModels struct {
	ProviderModels []ProviderModel
	LogicalModels  []LogicalModel
}

// New loads and validates the initial catalog before making it available.
func New(ctx context.Context, providerMgr providerResolver, logger *zap.Logger, opts Options) (*Catalog, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	c := &Catalog{
		staticProviderModels: make(map[[2]string]ProviderModel, len(opts.StaticModels.ProviderModels)),
		staticLogicalModels:  make(map[string]LogicalModel, len(opts.StaticModels.LogicalModels)),
		store:                opts.ProviderModelStore,
		logicalStore:         opts.LogicalModelStore,
		guard:                opts.ProviderModelGuard,
		logicalGuard:         opts.LogicalModelGuard,
		validateGeneration:   opts.ValidateGeneration,
		providerMgr:          providerMgr,
		snapshots:            map[string]providerDiscovery{},
		epochs:               map[string]uint64{},
		logger:               logger,
	}
	for _, m := range opts.StaticModels.ProviderModels {
		m = cloneProviderModel(m)
		m.Normalize()
		if err := m.Validate(); err != nil {
			return nil, err
		}
		key := [2]string{m.ProviderID, m.UpstreamModel}
		if _, ok := c.staticProviderModels[key]; ok {
			return nil, fmt.Errorf("duplicate static ProviderModel %q/%q", key[0], key[1])
		}
		m.ReadOnly = true
		c.staticProviderModels[key] = m
	}
	for _, m := range opts.StaticModels.LogicalModels {
		m = m.Clone()
		m.Normalize()
		if err := m.Validate(); err != nil {
			return nil, err
		}
		if _, ok := c.staticLogicalModels[m.ID]; ok {
			return nil, fmt.Errorf("duplicate static LogicalModel %q", m.ID)
		}
		m.ReadOnly = true
		c.staticLogicalModels[m.ID] = m
	}
	if err := c.refreshModels(ctx); err != nil {
		return nil, err
	}
	c.discovery.ctx, c.discovery.cancel = context.WithCancel(context.Background())
	return c, nil
}

// RefreshModels publishes only a fully decoded generation. Resolution never reads storage.
func (c *Catalog) RefreshModels(ctx context.Context) error {
	return configmgr.GuardMutation(c.guard, ctx, configmgr.MutationRefresh, "", nil, func(ctx context.Context) error {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		return c.refreshModels(ctx)
	})
}

func (c *Catalog) refreshModels(ctx context.Context) error {
	models, err := c.loadProviderModels(ctx)
	if err != nil {
		return err
	}
	pm := make(map[[2]string]ProviderModel, len(models)+len(c.staticProviderModels))
	for _, m := range models {
		key := [2]string{m.ProviderID, m.UpstreamModel}
		if _, exists := pm[key]; exists {
			return fmt.Errorf("duplicate stored ProviderModel %q/%q", key[0], key[1])
		}
		pm[key] = cloneProviderModel(m)
	}
	for key, m := range c.staticProviderModels {
		if _, exists := pm[key]; exists {
			return fmt.Errorf("static/dynamic ProviderModel conflict %q/%q", key[0], key[1])
		}
		pm[key] = cloneProviderModel(m)
		models = append(models, cloneProviderModel(m))
	}
	lm := map[string]LogicalModel{}
	for id, m := range c.staticLogicalModels {
		lm[id] = m.Clone()
	}
	if c.logicalStore != nil {
		items, err := c.logicalStore.List(ctx)
		if err != nil {
			return err
		}
		for _, item := range items {
			m, ok := item.(*LogicalModel)
			if !ok || m == nil {
				return fmt.Errorf("unexpected logical model type %T", item)
			}
			v := m.Clone()
			v.ReadOnly = false
			v.Normalize()
			if err := v.Validate(); err != nil {
				return err
			}
			if _, exists := lm[v.ID]; exists {
				return fmt.Errorf("static/dynamic LogicalModel conflict %q", v.ID)
			}
			lm[v.ID] = v
		}
	}
	if c.validateGeneration != nil {
		logical := make([]LogicalModel, 0, len(lm))
		for _, m := range lm {
			logical = append(logical, m.Clone())
		}
		if err := c.validateGeneration(ctx, models, logical); err != nil {
			return err
		}
	}
	c.mu.Lock()
	c.models = pm
	c.logicalModels = lm
	c.mu.Unlock()
	return nil
}
