package modelcatalog

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"github.com/cloudwego/eino/schema"
)

type testProviderResolver struct {
	provider provider.Provider
	err      error
}

func newTestCatalog(t *testing.T, resolver providerResolver) *Catalog {
	t.Helper()
	catalog, err := New(t.Context(), resolver, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func (r testProviderResolver) ResolveProvider(context.Context, string) (provider.Provider, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.provider, nil
}

type testProvider struct {
	cfg    provider.ProviderConfig
	models []provider.ModelInfo
	err    error
}

func (p testProvider) Chat(context.Context, *provider.ChatRequest) (*provider.ChatResponse, error) {
	return nil, errors.New("not implemented")
}

func (p testProvider) StreamChat(context.Context, *provider.ChatRequest) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("not implemented")
}

func (p testProvider) ListModels(context.Context) ([]provider.ModelInfo, error) {
	if p.err != nil {
		return nil, p.err
	}
	return append([]provider.ModelInfo(nil), p.models...), nil
}

func (p testProvider) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{Streaming: true}
}

func (p testProvider) Config() provider.ProviderConfig {
	return p.cfg
}

type blockingDiscoveryProvider struct {
	testProvider
	started, release chan struct{}
}

type retiredDiscoveryResolver struct {
	provider provider.Provider
	retired  atomic.Bool
}

func (r *retiredDiscoveryResolver) ResolveProvider(context.Context, string) (provider.Provider, error) {
	if r.retired.Load() {
		return nil, errors.New("provider removed")
	}
	return r.provider, nil
}

func (p blockingDiscoveryProvider) ListModels(context.Context) ([]provider.ModelInfo, error) {
	close(p.started)
	<-p.release
	return []provider.ModelInfo{{ID: "old"}}, nil
}

func TestInvalidationPreventsLateDiscoveryPublication(t *testing.T) {
	p := blockingDiscoveryProvider{testProvider: testProvider{cfg: provider.ProviderConfig{Id: "p", ProviderType: "openai"}}, started: make(chan struct{}), release: make(chan struct{})}
	resolver := &retiredDiscoveryResolver{provider: p}
	catalog := newTestCatalog(t, resolver)
	done := make(chan error, 1)
	go func() { done <- catalog.RefreshProvider(t.Context(), "p") }()
	<-p.started
	catalog.InvalidateProvider("p")
	resolver.retired.Store(true)
	close(p.release)
	if err := <-done; err == nil {
		t.Fatal("retired discovery reported publication success")
	}
	snapshots, err := catalog.ListProviderSnapshots(t.Context(), "p")
	if err == nil || len(snapshots) != 0 {
		t.Fatalf("late discovery republished deleted provider: %v, %v", snapshots, err)
	}
}

func TestListProviderSnapshotsRefreshesOnFirstRead(t *testing.T) {
	t.Parallel()

	catalog := newTestCatalog(t, testProviderResolver{
		provider: testProvider{
			cfg: provider.ProviderConfig{Id: "zhipu-main", ProviderType: "zhipu"},
			models: []provider.ModelInfo{{
				ID:          "glm-4.5",
				DisplayName: "GLM-4.5",
			}},
		},
	})

	items, err := catalog.ListProviderSnapshots(context.Background(), "zhipu-main")
	if err != nil {
		t.Fatalf("ListProviderSnapshots returned error: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("snapshot count = %d, want 1", len(items))
	}
	if items[0].UpstreamModel != "glm-4.5" {
		t.Fatalf("upstream model = %q, want glm-4.5", items[0].UpstreamModel)
	}
	if items[0].Status != SnapshotStatusOK {
		t.Fatalf("snapshot status = %q, want %q", items[0].Status, SnapshotStatusOK)
	}
}

func TestDiscoveryRejectsConflictingReportsForTheSameModel(t *testing.T) {
	original := provider.ModelInfo{ID: "model", CapabilitySource: provider.ModelCapabilityReported,
		Capabilities: provider.ModelCapabilities{Streaming: true}}
	p := &testProvider{models: []provider.ModelInfo{original, original}}
	catalog := newTestCatalog(t, testProviderResolver{provider: p})
	if err := catalog.RefreshProvider(t.Context(), "p"); err != nil {
		t.Fatal(err)
	}
	items, err := catalog.ListProviderSnapshots(t.Context(), "p")
	if err != nil || len(items) != 1 || items[0].Status != SnapshotStatusOK {
		t.Fatalf("identical entries should produce one model: %v, %v", items, err)
	}

	conflict := original
	conflict.Capabilities.Streaming = false
	p.models = []provider.ModelInfo{conflict, original}
	if err := catalog.RefreshProvider(t.Context(), "p"); err == nil {
		t.Fatal("accepted incompatible capabilities for the same model")
	}
	items, err = catalog.ListProviderSnapshots(t.Context(), "p")
	if err != nil || len(items) != 1 || items[0].Status != SnapshotStatusError {
		t.Fatalf("invalid discovery should publish an error report: %v, %v", items, err)
	}
	resolved, ok, err := catalog.GetResolvedProviderModel(t.Context(), "p", "model")
	if err != nil || !ok || !resolved.Capabilities.Streaming {
		t.Fatalf("invalid discovery replaced the last successful model: %v, %t, %v", resolved, ok, err)
	}
}

func TestDiscoveryDropsQueuedProvidersWithoutBindings(t *testing.T) {
	catalog := newTestCatalog(t, nil)
	catalog.SetDiscoveryBindings([]ModelBinding{{ProviderID: "removed", UpstreamModel: "a"}, {ProviderID: "retained", UpstreamModel: "b"}})
	catalog.SetDiscoveryBindings([]ModelBinding{{ProviderID: "retained", UpstreamModel: "b"}})
	catalog.RediscoverProvider("removed")
	queue := catalog.discovery
	if len(queue.pending) != 1 || !queue.pending["retained"] {
		t.Fatalf("queued providers = %v, want retained only", queue.pending)
	}
}

func TestDiscoveryWarmsNewBindingsMissingFromSnapshot(t *testing.T) {
	p := &testProvider{
		cfg:    provider.ProviderConfig{Id: "p", ProviderType: "openai"},
		models: []provider.ModelInfo{{ID: "existing"}},
	}
	catalog := newTestCatalog(t, testProviderResolver{provider: p})
	if err := catalog.RefreshProvider(t.Context(), "p"); err != nil {
		t.Fatal(err)
	}
	bindings := []ModelBinding{{ProviderID: "p", UpstreamModel: "existing"}}
	catalog.SetDiscoveryBindings(bindings)
	if catalog.discovery.pending["p"] {
		t.Fatal("cached binding queued another discovery")
	}
	catalog.SetDiscoveryBindings(append(bindings, ModelBinding{ProviderID: "p", UpstreamModel: "new"}))
	if !catalog.discovery.pending["p"] {
		t.Fatal("new uncached binding did not queue discovery")
	}
	p.models = append(p.models, provider.ModelInfo{ID: "new"})
	catalog.StartDiscovery()
	catalog.mu.RLock()
	done := catalog.discovery.done
	catalog.mu.RUnlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("discovery did not finish")
		}
	}
	view, found, err := catalog.GetResolvedProviderModel(t.Context(), "p", "new")
	if err != nil || !found || view.Snapshot == nil {
		t.Fatalf("new binding was not discovered: view=%+v, found=%t, err=%v", view, found, err)
	}
}

type discoveryResolverFunc func(context.Context, string) (provider.Provider, error)

func (resolve discoveryResolverFunc) ResolveProvider(ctx context.Context, id string) (provider.Provider, error) {
	return resolve(ctx, id)
}

func TestBackgroundDiscoveryContinuesAfterProviderPanic(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	resolver := discoveryResolverFunc(func(ctx context.Context, id string) (provider.Provider, error) {
		if id == "faulty" {
			close(started)
			select {
			case <-release:
				panic("provider fixture")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return testProvider{models: []provider.ModelInfo{{ID: "model"}}}, nil
	})
	catalog := newTestCatalog(t, resolver)
	t.Cleanup(func() { _ = catalog.StopDiscovery(context.Background()) })
	bindings := []ModelBinding{{ProviderID: "faulty", UpstreamModel: "model"}}
	catalog.SetDiscoveryBindings(bindings)
	catalog.StartDiscovery()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first discovery did not start")
	}
	catalog.SetDiscoveryBindings(append(bindings, ModelBinding{ProviderID: "healthy", UpstreamModel: "model"}))
	catalog.mu.RLock()
	done := catalog.discovery.done
	catalog.mu.RUnlock()
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("discovery worker did not finish")
	}
	if _, found, err := catalog.GetResolvedProviderModel(t.Context(), "healthy", "model"); err != nil || !found {
		t.Fatalf("healthy provider was not discovered: found=%t, err=%v", found, err)
	}
}

func TestDiscoveredDefaultsUseConfiguredProviderCapabilities(t *testing.T) {
	model := provider.ModelInfo{
		Capabilities:     provider.ModelCapabilities{Vision: true, Embeddings: true},
		CapabilitySource: provider.ModelCapabilityDefault,
	}
	got, source := effectiveDiscoveredCaps(model, provider.ProviderCapabilities{Streaming: true, ContextWindow: 128000})
	want := provider.ModelCapabilities{Streaming: true, ContextWindow: 128000}
	if got != want || source != provider.ModelCapabilityDefault {
		t.Fatalf("capabilities = %+v (%s), want %+v (provider_defaults)", got, source, want)
	}
}

func TestListProviderSnapshotsReturnsErrorSnapshotWhenRefreshFails(t *testing.T) {
	t.Parallel()

	catalog := newTestCatalog(t, testProviderResolver{
		provider: testProvider{
			cfg: provider.ProviderConfig{Id: "zhipu-main", ProviderType: "zhipu"},
			err: errors.New("upstream /models is not supported"),
		},
	})

	items, err := catalog.ListProviderSnapshots(context.Background(), "zhipu-main")
	if err != nil {
		t.Fatalf("ListProviderSnapshots returned error: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("snapshot count = %d, want 1", len(items))
	}
	if items[0].Status != SnapshotStatusError {
		t.Fatalf("snapshot status = %q, want %q", items[0].Status, SnapshotStatusError)
	}
	if items[0].LastError == "" {
		t.Fatal("expected last_error to be populated")
	}
}
