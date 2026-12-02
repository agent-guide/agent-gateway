package modelcatalog

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/configmgr"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"go.uber.org/zap"
)

type Service interface {
	RefreshModels(ctx context.Context) error
	ListLogicalModels(ctx context.Context) ([]LogicalModel, error)
	GetLogicalModel(ctx context.Context, id string) (*LogicalModel, bool, error)
	CreateLogicalModel(ctx context.Context, model LogicalModel) error
	UpdateLogicalModel(ctx context.Context, model LogicalModel) error
	DeleteLogicalModel(ctx context.Context, id string) error
	RefreshProvider(ctx context.Context, providerID string) error
	ListProviderModels(ctx context.Context, filter ProviderModelFilter) ([]ProviderModel, error)
	GetProviderModel(ctx context.Context, providerID string, upstreamModel string) (*ProviderModel, bool, error)
	GetResolvedProviderModel(ctx context.Context, providerID string, upstreamModel string) (*ResolvedProviderModel, bool, error)
	CreateProviderModel(ctx context.Context, model ProviderModel) error
	UpdateProviderModel(ctx context.Context, model ProviderModel) error
	DeleteProviderModel(ctx context.Context, providerID string, upstreamModel string) error
	ListProviderSnapshots(ctx context.Context, providerID string) ([]ProviderModelSnapshot, error)
}

type ProviderModelFilter struct {
	ProviderID string
}

type providerResolver interface {
	ResolveProvider(ctx context.Context, providerID string) (provider.Provider, error)
}

type service struct {
	staticProviderModels map[[2]string]ProviderModel
	staticLogicalModels  map[string]LogicalModel
	initialError         error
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

func NewService(store configstore.ConfigStore, providerMgr providerResolver, logger *zap.Logger, guards ...configmgr.MutationGuard[ProviderModel]) Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	s := &service{
		guard:  configmgr.SelectMutationGuard(guards),
		models: map[[2]string]ProviderModel{}, logicalModels: map[string]LogicalModel{},
		store:       store,
		providerMgr: providerMgr,
		snapshots:   map[string]providerDiscovery{},
		epochs:      map[string]uint64{},
		logger:      logger,
	}
	s.discovery.ctx, s.discovery.cancel = context.WithCancel(context.Background())
	s.initialError = s.RefreshModels(context.Background())
	return s
}

func (s *service) RefreshProvider(ctx context.Context, providerID string) error {
	s.mu.Lock()
	epoch := s.epochs[providerID]
	s.discovery.sequence++
	sequence := s.discovery.sequence
	s.mu.Unlock()
	if s.providerMgr == nil {
		s.logger.Error("provider model discovery cannot run without provider manager",
			zap.String("provider_id", providerID))
		return fmt.Errorf("provider manager is not configured")
	}
	s.logger.Info("refreshing provider model discovery",
		zap.String("provider_id", providerID))
	prov, err := s.providerMgr.ResolveProvider(ctx, providerID)
	if err != nil {
		s.logger.Error("provider model discovery failed to resolve provider",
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
	snapshots := make([]ProviderModelSnapshot, 0, len(models))
	var byModel map[string]ProviderModelSnapshot
	if err != nil {
		snapshots = append(snapshots, ProviderModelSnapshot{
			ProviderID:   providerID,
			ProviderType: cfg.ProviderType,
			Status:       SnapshotStatusError,
			FetchedAt:    now,
			LastError:    err.Error(),
		})
		s.logger.Warn("provider model discovery request failed",
			zap.String("provider_id", providerID),
			zap.String("provider_type", cfg.ProviderType),
			zap.Error(err))
	} else {
		byModel = make(map[string]ProviderModelSnapshot, len(models))
		defaults := prov.Capabilities()
		for _, model := range models {
			upstream := firstNonEmpty(strings.TrimSpace(model.ID), strings.TrimSpace(model.Name))
			if upstream == "" {
				continue
			}
			caps, source := effectiveDiscoveredCaps(model, defaults)
			snapshot := ProviderModelSnapshot{
				ProviderID:       providerID,
				ProviderType:     cfg.ProviderType,
				UpstreamModel:    upstream,
				DisplayName:      firstNonEmpty(model.DisplayName, model.Name, model.ID),
				Description:      model.Description,
				Capabilities:     caps,
				CapabilitySource: source,
				Status:           SnapshotStatusOK,
				FetchedAt:        now,
			}
			snapshots = append(snapshots, snapshot)
			if _, exists := byModel[upstream]; !exists {
				byModel[upstream] = snapshot
			}
		}
		s.logger.Info("provider model discovery finished",
			zap.String("provider_id", providerID),
			zap.String("provider_type", cfg.ProviderType),
			zap.Int("model_count", len(models)))
	}
	s.mu.Lock()
	if s.epochs[providerID] != epoch {
		s.mu.Unlock()
		return fmt.Errorf("provider %q discovery generation was retired", providerID)
	}
	current := s.snapshots[providerID]
	if sequence > current.reportSequence {
		current.report = snapshots
		current.reportSequence = sequence
	}
	if err == nil && sequence > current.modelsSequence {
		current.models = byModel
		current.modelsSequence = sequence
	}
	s.snapshots[providerID] = current
	s.mu.Unlock()
	return err
}

// InvalidateProvider retires discovery state after a committed Provider change.
// In-flight discovery may finish but cannot republish the retired generation.
func InvalidateProvider(svc Service, id string) {
	if s, ok := svc.(*service); ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.epochs == nil {
			s.epochs = map[string]uint64{}
		}
		s.epochs[id]++
		delete(s.snapshots, id)
	}
}

func (s *service) ListProviderSnapshots(ctx context.Context, providerID string) ([]ProviderModelSnapshot, error) {
	if providerID == "" {
		return nil, nil
	}
	s.mu.RLock()
	current, found := s.snapshots[providerID]
	s.mu.RUnlock()
	if !found {
		err := s.RefreshProvider(ctx, providerID)
		s.mu.RLock()
		current, found = s.snapshots[providerID]
		s.mu.RUnlock()
		if !found {
			return nil, err
		}
	}
	return append([]ProviderModelSnapshot(nil), current.report...), nil
}

func (s *service) ListProviderModels(ctx context.Context, filter ProviderModelFilter) ([]ProviderModel, error) {
	s.mu.RLock()
	if s.initialError != nil {
		err := s.initialError
		s.mu.RUnlock()
		return nil, err
	}
	managed := make([]ProviderModel, 0, len(s.models))
	for _, m := range s.models {
		managed = append(managed, cloneProviderModel(m))
	}
	s.mu.RUnlock()
	items := make([]ProviderModel, 0, len(managed))
	for _, item := range managed {
		if filter.ProviderID != "" && item.ProviderID != filter.ProviderID {
			continue
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ProviderID != items[j].ProviderID {
			return items[i].ProviderID < items[j].ProviderID
		}
		return items[i].UpstreamModel < items[j].UpstreamModel
	})
	return items, nil
}

func (s *service) GetProviderModel(ctx context.Context, providerID string, upstreamModel string) (*ProviderModel, bool, error) {
	managed, ok, err := s.getProviderModel(ctx, providerID, upstreamModel)
	if err != nil || !ok {
		return nil, ok, err
	}
	return &managed, true, nil
}

func (s *service) GetResolvedProviderModel(_ context.Context, providerID string, upstreamModel string) (*ResolvedProviderModel, bool, error) {
	s.mu.RLock()
	managed, ok := s.models[[2]string{providerID, upstreamModel}]
	snapshot, discovered := s.snapshots[providerID].models[upstreamModel]
	err := s.initialError
	s.mu.RUnlock()
	if err != nil {
		return nil, false, err
	}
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

func (s *service) CreateProviderModel(ctx context.Context, model ProviderModel) error {
	model.Normalize()
	if _, ok := s.staticProviderModels[[2]string{model.ProviderID, model.UpstreamModel}]; ok {
		return ErrStaticModelReadOnly
	}
	model.ReadOnly = false
	model = cloneProviderModel(model)
	model.Normalize()
	return configmgr.GuardMutation(s.guard, ctx, configmgr.MutationCreate, model.ProviderID, &model, func(ctx context.Context) error { return s.createProviderModel(ctx, model) })
}

func (s *service) createProviderModel(ctx context.Context, model ProviderModel) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	model.Normalize()
	if model.ProviderID == "" || model.UpstreamModel == "" {
		return fmt.Errorf("provider_id and upstream_model are required")
	}
	if s.store == nil {
		return fmt.Errorf("model store is not configured")
	}
	if err := s.store.Create(ctx, &model); err != nil {
		return err
	}
	s.mu.Lock()
	s.models[[2]string{model.ProviderID, model.UpstreamModel}] = cloneProviderModel(model)
	s.mu.Unlock()
	return nil
}

func (s *service) UpdateProviderModel(ctx context.Context, model ProviderModel) error {
	model.Normalize()
	if _, ok := s.staticProviderModels[[2]string{model.ProviderID, model.UpstreamModel}]; ok {
		return ErrStaticModelReadOnly
	}
	model.ReadOnly = false
	model = cloneProviderModel(model)
	model.Normalize()
	return configmgr.GuardMutation(s.guard, ctx, configmgr.MutationUpdate, model.ProviderID, &model, func(ctx context.Context) error { return s.updateProviderModel(ctx, model) })
}

func (s *service) updateProviderModel(ctx context.Context, model ProviderModel) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	model.Normalize()
	if model.ProviderID == "" || model.UpstreamModel == "" {
		return fmt.Errorf("provider_id and upstream_model are required")
	}
	if s.store == nil {
		return fmt.Errorf("model store is not configured")
	}
	if err := s.store.Update(ctx, &model); err != nil {
		return err
	}
	s.mu.Lock()
	s.models[[2]string{model.ProviderID, model.UpstreamModel}] = cloneProviderModel(model)
	s.mu.Unlock()
	return nil
}

func (s *service) DeleteProviderModel(ctx context.Context, providerID string, upstreamModel string) error {
	if _, ok := s.staticProviderModels[[2]string{providerID, upstreamModel}]; ok {
		return ErrStaticModelReadOnly
	}
	return configmgr.GuardMutation(s.guard, ctx, configmgr.MutationDelete, providerID, &ProviderModel{ProviderID: providerID, UpstreamModel: upstreamModel}, func(ctx context.Context) error { return s.deleteProviderModel(ctx, providerID, upstreamModel) })
}

func (s *service) deleteProviderModel(ctx context.Context, providerID string, upstreamModel string) error {
	if s.store == nil {
		return fmt.Errorf("model store is not configured")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.store.Delete(ctx, providerID, upstreamModel); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.models, [2]string{providerID, upstreamModel})
	s.mu.Unlock()
	return nil
}

func (s *service) loadProviderModels(ctx context.Context) ([]ProviderModel, error) {
	if s.store == nil {
		return nil, nil
	}
	items, err := s.store.List(ctx)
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

func (s *service) getProviderModel(ctx context.Context, providerID string, upstreamModel string) (ProviderModel, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.initialError != nil {
		return ProviderModel{}, false, s.initialError
	}
	model, ok := s.models[[2]string{providerID, upstreamModel}]
	return cloneProviderModel(model), ok, nil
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
