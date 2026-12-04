package modelcatalog

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"go.uber.org/zap"
)

type providerDiscovery struct {
	reportSequence uint64
	modelsSequence uint64
	report         []ProviderModelSnapshot
	models         map[string]ProviderModelSnapshot
}

// discoveryQueue is protected by the catalog mutex. One worker refreshes
// providers off the request path and exits when the queue is empty.
type discoveryQueue struct {
	ctx      context.Context
	cancel   context.CancelFunc
	started  bool
	done     chan struct{}
	watched  map[string]map[string]bool
	pending  map[string]bool
	sequence uint64
}

type ModelBinding struct {
	ProviderID    string
	UpstreamModel string
}

// StartDiscovery starts queued discovery after gateway assembly succeeds.
func (c *Catalog) StartDiscovery() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.discovery.started = true
	c.startDiscoveryWorkerLocked()
}

// SetDiscoveryBindings tracks bindings from published routes and logical models
// that need discovered capabilities. It schedules work without waiting for the upstream.
func (c *Catalog) SetDiscoveryBindings(routeBindings []ModelBinding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	needed := make(map[string]map[string]bool)
	track := func(providerID, upstreamModel string) {
		policy, configured := c.models[[2]string{providerID, upstreamModel}]
		if configured && (!policy.Enabled || policy.CapabilityOverrides != nil) {
			return
		}
		if needed[providerID] == nil {
			needed[providerID] = make(map[string]bool)
		}
		needed[providerID][upstreamModel] = true
	}
	for _, binding := range routeBindings {
		track(binding.ProviderID, binding.UpstreamModel)
	}
	for _, model := range c.logicalModels {
		if model.Disabled {
			continue
		}
		for _, candidate := range model.Candidates {
			track(candidate.ProviderID, candidate.UpstreamModel)
		}
	}
	for providerID := range c.discovery.pending {
		if needed[providerID] == nil {
			delete(c.discovery.pending, providerID)
		}
	}
	for providerID, models := range needed {
		for upstreamModel := range models {
			_, discovered := c.snapshots[providerID].models[upstreamModel]
			if !discovered && !c.discovery.watched[providerID][upstreamModel] {
				c.queueDiscoveryLocked(providerID)
				break
			}
		}
	}
	c.discovery.watched = needed
}

// RediscoverProvider warms bindings after a committed provider change.
func (c *Catalog) RediscoverProvider(providerID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.discovery.watched[providerID] != nil {
		c.queueDiscoveryLocked(providerID)
	}
}

func (c *Catalog) queueDiscoveryLocked(providerID string) {
	if c.discovery.ctx.Err() != nil {
		return
	}
	if c.discovery.pending == nil {
		c.discovery.pending = map[string]bool{}
	}
	c.discovery.pending[providerID] = true
	c.startDiscoveryWorkerLocked()
}

func (c *Catalog) startDiscoveryWorkerLocked() {
	if c.discovery.started && c.discovery.done == nil && len(c.discovery.pending) != 0 {
		c.discovery.done = make(chan struct{})
		go c.runDiscovery()
	}
}

func (c *Catalog) runDiscovery() {
	for {
		c.mu.Lock()
		var id string
		for providerID := range c.discovery.pending {
			id = providerID
			delete(c.discovery.pending, id)
			break
		}
		if id == "" || c.discovery.ctx.Err() != nil {
			close(c.discovery.done)
			c.discovery.done = nil
			c.mu.Unlock()
			return
		}
		missing := false
		for model := range c.discovery.watched[id] {
			if _, discovered := c.snapshots[id].models[model]; !discovered {
				missing = true
				break
			}
		}
		c.mu.Unlock()

		if !missing {
			continue
		}
		c.warmProvider(id)
	}
}

func (c *Catalog) warmProvider(id string) {
	ctx, cancel := context.WithTimeout(c.discovery.ctx, 5*time.Second)
	defer cancel()
	// Provider implementations run outside the HTTP recovery boundary here.
	defer func() {
		if recover() != nil {
			c.logger.Error("background provider model discovery panicked", zap.String("provider_id", id))
		}
	}()
	_ = c.RefreshProvider(ctx, id)
}

// StopDiscovery cancels and joins the worker before the host closes storage.
func (c *Catalog) StopDiscovery(ctx context.Context) error {
	c.discovery.cancel()
	c.mu.RLock()
	done := c.discovery.done
	c.mu.RUnlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Catalog) RefreshProvider(ctx context.Context, providerID string) error {
	c.mu.Lock()
	epoch := c.epochs[providerID]
	c.discovery.sequence++
	sequence := c.discovery.sequence
	c.mu.Unlock()
	if c.providerMgr == nil {
		c.logger.Error("provider model discovery cannot run without provider manager",
			zap.String("provider_id", providerID))
		return fmt.Errorf("provider manager is not configured")
	}
	c.logger.Info("refreshing provider model discovery",
		zap.String("provider_id", providerID))
	prov, err := c.providerMgr.ResolveProvider(ctx, providerID)
	if err != nil {
		c.logger.Error("provider model discovery failed to resolve provider",
			zap.String("provider_id", providerID),
			zap.Error(err))
		return err
	}
	cfg := prov.Config()
	models, err := prov.ListModels(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	now := time.Now().UTC()
	var snapshots []ProviderModelSnapshot
	var byModel map[string]ProviderModelSnapshot
	if err == nil {
		snapshots, byModel, err = buildDiscoverySnapshots(providerID, cfg.ProviderType, now, models, prov.Capabilities())
	}
	if err != nil {
		snapshots = []ProviderModelSnapshot{{
			ProviderID:   providerID,
			ProviderType: cfg.ProviderType,
			Status:       SnapshotStatusError,
			FetchedAt:    now,
			LastError:    err.Error(),
		}}
		c.logger.Warn("provider model discovery request failed",
			zap.String("provider_id", providerID),
			zap.String("provider_type", cfg.ProviderType),
			zap.Error(err))
	} else {
		c.logger.Info("provider model discovery finished",
			zap.String("provider_id", providerID),
			zap.String("provider_type", cfg.ProviderType),
			zap.Int("model_count", len(snapshots)))
	}
	c.mu.Lock()
	if c.epochs[providerID] != epoch {
		c.mu.Unlock()
		return fmt.Errorf("provider %q discovery generation was retired", providerID)
	}
	current := c.snapshots[providerID]
	if sequence > current.reportSequence {
		current.report = snapshots
		current.reportSequence = sequence
	}
	if err == nil && sequence > current.modelsSequence {
		current.models = byModel
		current.modelsSequence = sequence
	}
	c.snapshots[providerID] = current
	c.mu.Unlock()
	return err
}

func buildDiscoverySnapshots(providerID, providerType string, fetchedAt time.Time, models []provider.ModelInfo, defaults provider.ProviderCapabilities) ([]ProviderModelSnapshot, map[string]ProviderModelSnapshot, error) {
	snapshots := make([]ProviderModelSnapshot, 0, len(models))
	byModel := make(map[string]ProviderModelSnapshot, len(models))
	for _, model := range models {
		upstream := firstNonEmpty(strings.TrimSpace(model.ID), strings.TrimSpace(model.Name))
		if upstream == "" {
			continue
		}
		caps, source := effectiveDiscoveredCaps(model, defaults)
		if previous, exists := byModel[upstream]; exists {
			if previous.Capabilities != caps {
				return nil, nil, fmt.Errorf("conflicting capabilities for discovered model %q", upstream)
			}
			continue
		}
		snapshot := ProviderModelSnapshot{
			ProviderID:       providerID,
			ProviderType:     providerType,
			UpstreamModel:    upstream,
			DisplayName:      firstNonEmpty(model.DisplayName, model.Name, model.ID),
			Description:      model.Description,
			Capabilities:     caps,
			CapabilitySource: source,
			Status:           SnapshotStatusOK,
			FetchedAt:        fetchedAt,
		}
		snapshots = append(snapshots, snapshot)
		byModel[upstream] = snapshot
	}
	return snapshots, byModel, nil
}

// InvalidateProvider retires discovery state after a committed Provider change.
// In-flight discovery may finish but cannot republish the retired generation.
func (c *Catalog) InvalidateProvider(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epochs == nil {
		c.epochs = map[string]uint64{}
	}
	c.epochs[id]++
	delete(c.snapshots, id)
}

func (c *Catalog) ListProviderSnapshots(ctx context.Context, providerID string) ([]ProviderModelSnapshot, error) {
	if providerID == "" {
		return nil, nil
	}
	c.mu.RLock()
	current, found := c.snapshots[providerID]
	c.mu.RUnlock()
	if !found {
		err := c.RefreshProvider(ctx, providerID)
		c.mu.RLock()
		current, found = c.snapshots[providerID]
		c.mu.RUnlock()
		if !found {
			return nil, err
		}
	}
	return append([]ProviderModelSnapshot(nil), current.report...), nil
}

func firstNonEmpty(items ...string) string {
	for _, item := range items {
		if item != "" {
			return item
		}
	}
	return ""
}

func effectiveDiscoveredCaps(model provider.ModelInfo, summary provider.ProviderCapabilities) (provider.ModelCapabilities, provider.ModelCapabilitySource) {
	if model.CapabilitySource == provider.ModelCapabilityReported ||
		(model.CapabilitySource == "" && model.Capabilities != (provider.ModelCapabilities{})) {
		return model.Capabilities, provider.ModelCapabilityReported
	}
	return provider.ModelCapabilitiesFromProviderSummary(summary), provider.ModelCapabilityDefault
}
