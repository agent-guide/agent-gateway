package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	"github.com/agent-guide/agent-gateway/pkg/configmgr"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	configstoreschema "github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	configstoresqlite "github.com/agent-guide/agent-gateway/pkg/configstore/sqlite"
	connectorpkg "github.com/agent-guide/agent-gateway/pkg/connector"
	connectormcp "github.com/agent-guide/agent-gateway/pkg/connector/mcp"
	"github.com/agent-guide/agent-gateway/pkg/credential"
	dispatcherpkg "github.com/agent-guide/agent-gateway/pkg/dispatcher"
	"github.com/agent-guide/agent-gateway/pkg/gateway"
	agentroute "github.com/agent-guide/agent-gateway/pkg/gateway/agentroute"
	llmroutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	mcproute "github.com/agent-guide/agent-gateway/pkg/gateway/mcproute"
	mcptracking "github.com/agent-guide/agent-gateway/pkg/gateway/mcproute/tracking"
	"github.com/agent-guide/agent-gateway/pkg/gateway/modelcatalog"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	virtualkeypkg "github.com/agent-guide/agent-gateway/pkg/gateway/virtualkey"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/deepseek"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/openai"
	"github.com/cloudwego/eino/schema"
)

type testConfigStore struct {
	providerStore   configstore.ConfigStore
	routeStore      configstore.ConfigStore
	connectorStore  configstore.ConfigStore
	virtualKeyStore configstore.ConfigStore
	modelStore      configstore.ConfigStore
	agentStore      configstore.ConfigStore
}

type adminCaptureSink struct {
	events []any
}

func (s *adminCaptureSink) Enqueue(v any) bool {
	s.events = append(s.events, v)
	return true
}

func newTestAgentGateway(configStoreBackend configstore.ConfigStoreBackend, _ any, _ any, staticRoutes []llmroutepkg.LLMRoute, _ []virtualkeypkg.VirtualKey, staticProviders ...map[string]provider.Provider) *gateway.AgentGateway {
	var providers map[string]provider.Provider
	if len(staticProviders) > 0 {
		providers = staticProviders[0]
	}
	staticLLMRoutes := make([]routecore.RouteConfig, 0, len(staticRoutes))
	for _, route := range staticRoutes {
		cfg, err := route.ToConfig()
		if err != nil {
			panic(err)
		}
		staticLLMRoutes = append(staticLLMRoutes, cfg)
	}
	if mock, ok := configStoreBackend.(*testConfigStore); ok && mock.modelStore == nil {
		models := &testModelStore{items: map[string]*modelcatalog.ProviderModel{}}
		if mock.providerStore != nil {
			items, _ := mock.providerStore.List(context.Background())
			for _, item := range items {
				v, ok := item.(*provider.ProviderConfig)
				if !ok {
					continue
				}
				id := v.Id
				models.items[id+"\x00gpt-4.1"] = &modelcatalog.ProviderModel{ProviderID: id, UpstreamModel: "gpt-4.1", Enabled: true}
			}
		}
		var configs []routecore.RouteConfig
		if mock.routeStore != nil {
			if store, ok := mock.routeStore.(*testRouteStore); ok {
				for _, cfg := range store.items {
					configs = append(configs, *cfg)
				}
			}
		}
		configs = append(configs, staticLLMRoutes...)
		for _, cfg := range configs {
			r, err := llmroutepkg.NewLLMRouteFromConfig(cfg)
			if err != nil {
				continue
			}
			if policy := r.TargetPolicy; policy != nil {
				for _, target := range policy.ModelTargets {
					if target.Kind == "provider-model" {
						models.items[target.ProviderID+"\x00"+target.UpstreamModel] = &modelcatalog.ProviderModel{ProviderID: target.ProviderID, UpstreamModel: target.UpstreamModel, Enabled: true}
					}
				}
			}
		}
		mock.modelStore = models
	}
	agentGateway := gateway.NewAgentGateway()
	if err := agentGateway.Bootstrap(context.Background(), gateway.BootstrapOptions{
		ConfigStoreBackend: configStoreBackend,
		StaticLLMRoutes:    staticLLMRoutes,
		StaticProviders:    providers,
	}); err != nil {
		panic(err)
	}
	return agentGateway
}

func (s *testConfigStore) Register(string, configstore.StoreSchema) error {
	return nil
}

func (s *testConfigStore) Get(name string) (configstore.ConfigStore, error) {
	switch name {
	case configstoreschema.StoreProviders:
		return s.providerStore, nil
	case configstoreschema.StoreRoutes:
		return s.routeStore, nil
	case configstoreschema.StoreConnectors:
		return s.connectorStore, nil
	case configstoreschema.StoreVirtualKeys:
		return s.virtualKeyStore, nil
	case configstoreschema.StoreLogicalModels:
		return nil, nil
	case configstoreschema.StoreProviderModels:
		return s.modelStore, nil
	case configstoreschema.StoreAgents:
		return s.agentStore, nil
	case configstoreschema.StoreCredentials, configstoreschema.StoreACPLaunchers:
		return nil, nil
	default:
		return nil, configstore.ErrNotFound
	}
}

type testModelStore struct {
	items map[string]*modelcatalog.ProviderModel
}

func (s *testModelStore) List(_ context.Context) ([]any, error) {
	out := make([]any, 0, len(s.items))
	for _, item := range s.items {
		cloned := *item
		out = append(out, &cloned)
	}
	return out, nil
}

func (s *testModelStore) ListByTag(context.Context, string) ([]any, error) {
	return s.List(context.Background())
}

func (s *testModelStore) ListByTagPrefix(context.Context, string) ([]any, error) {
	return s.List(context.Background())
}

func (s *testModelStore) Get(_ context.Context, keyParts ...any) (any, error) {
	providerID, _ := keyParts[0].(string)
	upstreamModel, _ := keyParts[1].(string)
	item, ok := s.items[providerID+"\x00"+upstreamModel]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	cloned := *item
	return &cloned, nil
}

func (s *testModelStore) Create(_ context.Context, obj any) error {
	item, ok := obj.(*modelcatalog.ProviderModel)
	if !ok {
		return errors.New("unexpected type")
	}
	if s.items == nil {
		s.items = map[string]*modelcatalog.ProviderModel{}
	}
	key := item.ProviderID + "\x00" + item.UpstreamModel
	if _, exists := s.items[key]; exists {
		return errors.New("provider model already exists")
	}
	cloned := *item
	s.items[key] = &cloned
	return nil
}

func (s *testModelStore) Update(_ context.Context, obj any) error {
	item, ok := obj.(*modelcatalog.ProviderModel)
	if !ok {
		return errors.New("unexpected type")
	}
	if s.items == nil {
		s.items = map[string]*modelcatalog.ProviderModel{}
	}
	key := item.ProviderID + "\x00" + item.UpstreamModel
	if _, exists := s.items[key]; !exists {
		return configstore.ErrNotFound
	}
	cloned := *item
	s.items[key] = &cloned
	return nil
}

func (s *testModelStore) Delete(_ context.Context, keyParts ...any) error {
	providerID, _ := keyParts[0].(string)
	upstreamModel, _ := keyParts[1].(string)
	delete(s.items, providerID+"\x00"+upstreamModel)
	return nil
}

func (s *testModelStore) GetByIndex(context.Context, string, any) (any, error) {
	return nil, configstore.ErrNotFound
}

type testRouteStore struct {
	items map[string]*routecore.RouteConfig
	tags  map[string]string
}

func testAdminRoute(cfg llmroutepkg.RouteConfig, protocol llmroutepkg.RouteProtocol, targetPolicy *llmroutepkg.RouteModelPolicy) llmroutepkg.LLMRoute {
	cfg.Protocol = protocol
	return llmroutepkg.LLMRoute{
		RouteMetadata: cfg.Metadata(),
		TargetPolicy:  targetPolicy,
	}
}

type testMCPRouteStore struct {
	items map[string]*routecore.RouteConfig
	tags  map[string]string
}

type testConnectorStore struct {
	items map[string]*connectorpkg.ConnectorConfig
	tags  map[string]string
}

func (s *testRouteStore) ListByTag(_ context.Context, tag string) ([]any, error) {
	out := make([]any, 0, len(s.items))
	for id, item := range s.items {
		if tag != "" && s.tags[id] != tag {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *testRouteStore) List(ctx context.Context) ([]any, error) {
	return s.ListByTag(ctx, "")
}

func (s *testRouteStore) ListByTagPrefix(_ context.Context, tagPrefix string) ([]any, error) {
	out := make([]any, 0, len(s.items))
	for id, item := range s.items {
		if tagPrefix != "" && !strings.HasPrefix(s.tags[id], tagPrefix) {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *testRouteStore) Create(_ context.Context, obj any) error {
	tag := ""
	if carrier, ok := obj.(interface{ ConfigStoreTag() string }); ok {
		tag = carrier.ConfigStoreTag()
	}
	if unwrapper, ok := obj.(interface{ ConfigStoreObject() any }); ok {
		obj = unwrapper.ConfigStoreObject()
	}
	cfg, ok := obj.(*routecore.RouteConfig)
	if !ok || cfg == nil {
		return errors.New("unexpected type")
	}
	if s.items == nil {
		s.items = map[string]*routecore.RouteConfig{}
	}
	if s.tags == nil {
		s.tags = map[string]string{}
	}
	cloned := *cfg
	s.items[cloned.ID] = &cloned
	s.tags[cloned.ID] = tag
	return nil
}

func (s *testRouteStore) Update(ctx context.Context, obj any) error {
	if unwrapper, ok := obj.(interface{ ConfigStoreObject() any }); ok {
		obj = unwrapper.ConfigStoreObject()
	}
	cfg, ok := obj.(*routecore.RouteConfig)
	if !ok || cfg == nil {
		return errors.New("unexpected type")
	}
	if _, ok := s.items[cfg.ID]; !ok {
		return configstore.ErrNotFound
	}
	return s.Create(ctx, obj)
}

func (s *testRouteStore) Delete(_ context.Context, keyParts ...any) error {
	id, _ := keyParts[0].(string)
	delete(s.items, id)
	delete(s.tags, id)
	return nil
}

func (s *testRouteStore) Get(_ context.Context, keyParts ...any) (any, error) {
	id, _ := keyParts[0].(string)
	item, ok := s.items[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	cloned := *item
	return &cloned, nil
}

func mustRouteConfig(t *testing.T, route llmroutepkg.LLMRoute) *routecore.RouteConfig {
	t.Helper()
	cfg, err := route.ToConfig()
	if err != nil {
		t.Fatalf("ToConfig returned error: %v", err)
	}
	return &cfg
}

func mustMCPRouteConfig(t *testing.T, route mcproute.MCPRoute) *routecore.RouteConfig {
	t.Helper()
	cfg, err := route.ToConfig()
	if err != nil {
		t.Fatalf("ToConfig returned error: %v", err)
	}
	return &cfg
}

func (s *testRouteStore) GetByIndex(context.Context, string, any) (any, error) {
	return nil, configstore.ErrNotFound
}

func (s *testMCPRouteStore) ListByTag(_ context.Context, tag string) ([]any, error) {
	out := make([]any, 0, len(s.items))
	for id, item := range s.items {
		if tag != "" && s.tags[id] != tag {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *testMCPRouteStore) List(ctx context.Context) ([]any, error) {
	return s.ListByTag(ctx, "")
}

func (s *testMCPRouteStore) ListByTagPrefix(_ context.Context, tagPrefix string) ([]any, error) {
	out := make([]any, 0, len(s.items))
	for id, item := range s.items {
		if tagPrefix != "" && !strings.HasPrefix(s.tags[id], tagPrefix) {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *testMCPRouteStore) Create(_ context.Context, obj any) error {
	tag := ""
	if carrier, ok := obj.(interface{ ConfigStoreTag() string }); ok {
		tag = carrier.ConfigStoreTag()
	}
	if unwrapper, ok := obj.(interface{ ConfigStoreObject() any }); ok {
		obj = unwrapper.ConfigStoreObject()
	}
	cfg, ok := obj.(*routecore.RouteConfig)
	if !ok || cfg == nil {
		return errors.New("unexpected type")
	}
	if s.items == nil {
		s.items = map[string]*routecore.RouteConfig{}
	}
	if s.tags == nil {
		s.tags = map[string]string{}
	}
	cloned := *cfg
	s.items[cloned.ID] = &cloned
	s.tags[cloned.ID] = tag
	return nil
}

func (s *testMCPRouteStore) Update(ctx context.Context, obj any) error {
	if unwrapper, ok := obj.(interface{ ConfigStoreObject() any }); ok {
		obj = unwrapper.ConfigStoreObject()
	}
	cfg, ok := obj.(*routecore.RouteConfig)
	if !ok || cfg == nil {
		return errors.New("unexpected type")
	}
	if _, ok := s.items[cfg.ID]; !ok {
		return configstore.ErrNotFound
	}
	return s.Create(ctx, obj)
}

func (s *testMCPRouteStore) Delete(_ context.Context, keyParts ...any) error {
	id, _ := keyParts[0].(string)
	delete(s.items, id)
	delete(s.tags, id)
	return nil
}

func (s *testMCPRouteStore) Get(_ context.Context, keyParts ...any) (any, error) {
	id, _ := keyParts[0].(string)
	item, ok := s.items[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	cloned := *item
	return &cloned, nil
}

func (s *testMCPRouteStore) GetByIndex(context.Context, string, any) (any, error) {
	return nil, configstore.ErrNotFound
}

func (s *testConnectorStore) ListByTag(_ context.Context, tag string) ([]any, error) {
	out := make([]any, 0, len(s.items))
	for id, item := range s.items {
		if tag != "" && s.tags[id] != tag {
			continue
		}
		cloned := *item
		out = append(out, &cloned)
	}
	return out, nil
}

func (s *testConnectorStore) List(ctx context.Context) ([]any, error) {
	return s.ListByTag(ctx, "")
}

func (s *testConnectorStore) ListByTagPrefix(_ context.Context, tagPrefix string) ([]any, error) {
	out := make([]any, 0, len(s.items))
	for id, item := range s.items {
		if tagPrefix != "" && !strings.HasPrefix(s.tags[id], tagPrefix) {
			continue
		}
		cloned := *item
		out = append(out, &cloned)
	}
	return out, nil
}

func (s *testConnectorStore) Create(_ context.Context, obj any) error {
	tag := ""
	if carrier, ok := obj.(interface{ ConfigStoreTag() string }); ok {
		tag = carrier.ConfigStoreTag()
	}
	if unwrapper, ok := obj.(interface{ ConfigStoreObject() any }); ok {
		obj = unwrapper.ConfigStoreObject()
	}
	cfg, ok := obj.(*connectorpkg.ConnectorConfig)
	if !ok || cfg == nil {
		return errors.New("unexpected type")
	}
	if s.items == nil {
		s.items = map[string]*connectorpkg.ConnectorConfig{}
	}
	if s.tags == nil {
		s.tags = map[string]string{}
	}
	cloned := *cfg
	s.items[cloned.ID] = &cloned
	s.tags[cloned.ID] = tag
	return nil
}

func (s *testConnectorStore) Update(ctx context.Context, obj any) error {
	if unwrapper, ok := obj.(interface{ ConfigStoreObject() any }); ok {
		obj = unwrapper.ConfigStoreObject()
	}
	cfg, ok := obj.(*connectorpkg.ConnectorConfig)
	if !ok || cfg == nil {
		return errors.New("unexpected type")
	}
	if _, ok := s.items[cfg.ID]; !ok {
		return configstore.ErrNotFound
	}
	return s.Create(ctx, obj)
}

func (s *testConnectorStore) Delete(_ context.Context, keyParts ...any) error {
	id, _ := keyParts[0].(string)
	if _, ok := s.items[id]; !ok {
		return configstore.ErrNotFound
	}
	delete(s.items, id)
	delete(s.tags, id)
	return nil
}

func (s *testConnectorStore) Get(_ context.Context, keyParts ...any) (any, error) {
	id, _ := keyParts[0].(string)
	item, ok := s.items[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	cloned := *item
	return &cloned, nil
}

func (s *testConnectorStore) GetByIndex(context.Context, string, any) (any, error) {
	return nil, configstore.ErrNotFound
}

type testVirtualKeyStore struct {
	items map[string]*virtualkeypkg.VirtualKey
}

type testProviderConfigStore struct {
	items map[string]*provider.ProviderConfig
}

func (s *testProviderConfigStore) List(ctx context.Context) ([]any, error) {
	return s.ListByTag(ctx, "")
}

func (s *testProviderConfigStore) ListByTag(_ context.Context, name string) ([]any, error) {
	out := make([]any, 0, len(s.items))
	for _, item := range s.items {
		if name != "" && item.ProviderType != name {
			continue
		}
		cloned := *item
		out = append(out, &cloned)
	}
	return out, nil
}

func (s *testProviderConfigStore) ListByTagPrefix(ctx context.Context, tagPrefix string) ([]any, error) {
	return s.ListByTag(ctx, tagPrefix)
}

func (s *testProviderConfigStore) Create(_ context.Context, obj any) error {
	cfg, ok := obj.(*provider.ProviderConfig)
	if !ok {
		return errors.New("unexpected type")
	}
	if s.items == nil {
		s.items = map[string]*provider.ProviderConfig{}
	}
	cloned := *cfg
	s.items[cloned.Id] = &cloned
	return nil
}

func (s *testProviderConfigStore) Update(ctx context.Context, obj any) error {
	cfg, ok := obj.(*provider.ProviderConfig)
	if !ok {
		return errors.New("unexpected type")
	}
	if _, ok := s.items[cfg.Id]; !ok {
		return configstore.ErrNotFound
	}
	return s.Create(ctx, obj)
}

func (s *testProviderConfigStore) Delete(_ context.Context, keyParts ...any) error {
	id, _ := keyParts[0].(string)
	if _, ok := s.items[id]; !ok {
		return configstore.ErrNotFound
	}
	delete(s.items, id)
	return nil
}

func (s *testProviderConfigStore) Get(_ context.Context, keyParts ...any) (any, error) {
	id, _ := keyParts[0].(string)
	item, ok := s.items[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	cloned := *item
	return &cloned, nil
}

func (s *testProviderConfigStore) GetByIndex(context.Context, string, any) (any, error) {
	return nil, configstore.ErrNotFound
}

type stubAdminProvider struct {
	cfg    provider.ProviderConfig
	models []provider.ModelInfo
}

func (p *stubAdminProvider) Chat(context.Context, *provider.ChatRequest) (*provider.ChatResponse, error) {
	return nil, nil
}

func (p *stubAdminProvider) StreamChat(context.Context, *provider.ChatRequest) (*schema.StreamReader[*schema.Message], error) {
	return nil, nil
}

func (p *stubAdminProvider) ListModels(context.Context) ([]provider.ModelInfo, error) {
	return append([]provider.ModelInfo(nil), p.models...), nil
}

func (p *stubAdminProvider) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{}
}

func (p *stubAdminProvider) Config() provider.ProviderConfig {
	return p.cfg
}

func disabledAdminProviders(ids ...string) map[string]provider.Provider {
	providers := make(map[string]provider.Provider, len(ids))
	for _, id := range ids {
		providers[id] = &stubAdminProvider{cfg: provider.ProviderConfig{Id: id, ProviderType: id, Disabled: true}}
	}
	return providers
}

func (s *testVirtualKeyStore) ListByTag(_ context.Context, tag string) ([]any, error) {
	out := make([]any, 0, len(s.items))
	for _, item := range s.items {
		if tag != "" && item.Tag != tag {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *testVirtualKeyStore) List(ctx context.Context) ([]any, error) {
	return s.ListByTag(ctx, "")
}

func (s *testVirtualKeyStore) ListByTagPrefix(ctx context.Context, tagPrefix string) ([]any, error) {
	return s.ListByTag(ctx, tagPrefix)
}

func (s *testVirtualKeyStore) Create(_ context.Context, obj any) error {
	if unwrapper, ok := obj.(interface{ ConfigStoreObject() any }); ok {
		obj = unwrapper.ConfigStoreObject()
	}
	item, ok := obj.(*virtualkeypkg.VirtualKey)
	if !ok {
		return errors.New("unexpected type")
	}
	if s.items == nil {
		s.items = map[string]*virtualkeypkg.VirtualKey{}
	}
	cloned := *item
	s.items[cloned.ID] = &cloned
	return nil
}

func (s *testVirtualKeyStore) Update(ctx context.Context, obj any) error {
	item, ok := obj.(*virtualkeypkg.VirtualKey)
	if !ok {
		return errors.New("unexpected type")
	}
	if _, ok := s.items[item.ID]; !ok {
		return configstore.ErrNotFound
	}
	return s.Create(ctx, obj)
}

func (s *testVirtualKeyStore) Delete(_ context.Context, keyParts ...any) error {
	id, _ := keyParts[0].(string)
	delete(s.items, id)
	return nil
}

func (s *testVirtualKeyStore) Get(_ context.Context, keyParts ...any) (any, error) {
	id, _ := keyParts[0].(string)
	item, ok := s.items[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	return item, nil
}

func (s *testVirtualKeyStore) GetByIndex(_ context.Context, indexName string, value any) (any, error) {
	key, _ := value.(string)
	for _, item := range s.items {
		if item.Key == key {
			return item, nil
		}
	}
	return nil, configstore.ErrNotFound
}

func TestLLMRouteCRUD(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{providerStore: providerFixtures("openai"),
		routeStore: &testRouteStore{items: map[string]*routecore.RouteConfig{}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	createBody, err := json.Marshal(llmroutepkg.LLMRoute{
		RouteMetadata: llmroutepkg.RouteMetadata{ID: "chat-prod", Protocol: llmroutepkg.RouteProtocolOpenAI},
		TargetPolicy: &llmroutepkg.RouteModelPolicy{
			DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "openai", UpstreamModel: "gpt-4.1"}},
		},
	})
	if err != nil {
		t.Fatalf("marshal route: %v", err)
	}

	createReq := httptest.NewRequest(http.MethodPost, "/admin/llm/routes", bytes.NewReader(createBody))
	createReq.Header.Set("Authorization", "Bearer "+token)
	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("unexpected create status: got %d want %d", createRec.Code, http.StatusCreated)
	}

	var created LLMRouteView
	if err := json.NewDecoder(createRec.Body).Decode(&created); err != nil {
		t.Fatalf("decode created route: %v", err)
	}
	if created.CreatedAt.IsZero() {
		t.Fatal("created route CreatedAt is zero")
	}
	if created.UpdatedAt.IsZero() {
		t.Fatal("created route UpdatedAt is zero")
	}
	if created.Source != "store" || created.ReadOnly {
		t.Fatalf("unexpected created route metadata: %#v", created)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/admin/llm/routes/chat-prod", nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("unexpected get status: got %d want %d", getRec.Code, http.StatusOK)
	}

	var got LLMRouteView
	if err := json.NewDecoder(getRec.Body).Decode(&got); err != nil {
		t.Fatalf("decode route: %v", err)
	}
	if got.ID != "chat-prod" {
		t.Fatalf("unexpected route id: got %q want %q", got.ID, "chat-prod")
	}
	gotCfg, err := got.LLMRoute()
	if err != nil {
		t.Fatalf("decode route config: %v", err)
	}
	directPolicy := gotCfg.TargetPolicy
	if directPolicy == nil || directPolicy.ModelTargets[0].ProviderID != "openai" {
		t.Fatalf("unexpected target_policy: %#v", gotCfg.TargetPolicy)
	}
	if got.Source != "store" || got.ReadOnly {
		t.Fatalf("unexpected route metadata: %#v", got)
	}
	if !got.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("got CreatedAt = %v, want %v", got.CreatedAt, created.CreatedAt)
	}
}

func TestAgentRouteCRUD(t *testing.T) {
	backend, err := configstore.OpenBackend(t.Context(), "sqlite", configstoresqlite.Config{SQLitePath: t.TempDir() + "/config.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := configstoreschema.RegisterDefaultStores(backend); err != nil {
		t.Fatal(err)
	}
	gw := newTestAgentGateway(backend, nil, nil, nil, nil)
	if err := gw.AgentManager().Create(t.Context(), agentpkg.Agent{
		ID: "assistant", Name: "Assistant",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{CardURL: "https://example.com/.well-known/agent-card.json", Protocol: "a2a"}},
	}); err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(gw, nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	createBody := `{"id":"assistant","agent_id":"assistant","protocol":"at","match_policy":{"path_prefix":"/agents/assistant"},"auth_policy":{"require_virtual_key":true}}`
	legacyBody := strings.Replace(createBody, `"protocol":"at"`, `"protocol":"agent"`, 1)
	legacyCreate := httptest.NewRecorder()
	handler.ServeHTTP(legacyCreate, httptest.NewRequest(http.MethodPost, "/admin/agents/routes", strings.NewReader(legacyBody)))
	if legacyCreate.Code != http.StatusBadRequest || !strings.Contains(legacyCreate.Body.String(), "protocol must be") {
		t.Fatalf("create with removed protocol: status=%d body=%s", legacyCreate.Code, legacyCreate.Body.String())
	}
	createReq := httptest.NewRequest(http.MethodPost, "/admin/agents/routes", strings.NewReader(createBody))
	createReq.Header.Set("Authorization", "Bearer "+token)
	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create AgentRouteConfig: status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	if !strings.Contains(createRec.Body.String(), `"protocol":"at"`) {
		t.Fatalf("create response must publish the canonical protocol: %s", createRec.Body.String())
	}
	var created AgentRouteView
	if err := json.NewDecoder(createRec.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if created.Kind != agentroute.RouteKindAgent || created.Protocol != agentroute.RouteProtocolAT || created.AgentID != "assistant" {
		t.Fatalf("created AgentRouteConfig = %#v", created)
	}
	legacyUpdate := httptest.NewRecorder()
	handler.ServeHTTP(legacyUpdate, httptest.NewRequest(http.MethodPut, "/admin/agents/routes/assistant", strings.NewReader(legacyBody)))
	if legacyUpdate.Code != http.StatusBadRequest || !strings.Contains(legacyUpdate.Body.String(), "protocol must be") {
		t.Fatalf("update with removed protocol: status=%d body=%s", legacyUpdate.Code, legacyUpdate.Body.String())
	}

	getReq := httptest.NewRequest(http.MethodGet, "/admin/agents/routes/assistant", nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("get AgentRouteConfig: status=%d body=%s", getRec.Code, getRec.Body.String())
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/admin/agents/routes/assistant", nil)
	deleteReq.Header.Set("Authorization", "Bearer "+token)
	deleteRec := httptest.NewRecorder()
	handler.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusOK {
		t.Fatalf("delete AgentRouteConfig: status=%d body=%s", deleteRec.Code, deleteRec.Body.String())
	}
}

func TestAgentIDWithRoutesPrefixIsNotDispatchedAsAgentRoute(t *testing.T) {
	backend, err := configstore.OpenBackend(t.Context(), "sqlite", configstoresqlite.Config{SQLitePath: t.TempDir() + "/config.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := configstoreschema.RegisterDefaultStores(backend); err != nil {
		t.Fatal(err)
	}
	gw := newTestAgentGateway(backend, nil, nil, nil, nil)
	if err := gw.AgentManager().Create(t.Context(), agentpkg.Agent{
		ID: "routesXYZ", Name: "Routes Prefix",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{CardURL: "https://example.com/.well-known/agent-card.json", Protocol: "a2a"}},
	}); err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(gw, nil)
	token := loginForTest(t, handler, "admin", "secret-pass")
	for _, path := range []string{"/admin/agents/routesXYZ", "/admin/agents/routesXYZ/workspace"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestLegacyRuntimeAdminSurfacesAreNotRegistered(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		routeStore: &testRouteStore{items: map[string]*routecore.RouteConfig{}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")
	for _, path := range []string{"/admin/acp/services", "/admin/acp/routes", "/admin/builtin/routes"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status=%d body=%s, want 404", path, rec.Code, rec.Body.String())
		}
	}
}

func TestRemovedAdminEndpointsAreNotRegistered(t *testing.T) {
	handler := NewHandler(nil, nil)
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "/admin/memory/config"},
		{http.MethodPut, "/admin/memory/config"},
		{http.MethodGet, "/admin/memory/search"},
		{http.MethodGet, "/admin/metrics/acp/summary"},
		{http.MethodGet, "/admin/metrics/mcp/tools/summary"},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(endpoint.method, endpoint.path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: status=%d, want 404", endpoint.method, endpoint.path, rec.Code)
		}
	}
}

func TestLLMRouteUpdatePreservesCreatedAt(t *testing.T) {
	createdAt := time.Now().UTC().Add(-time.Hour).Round(0)
	updatedAt := createdAt
	handler := NewHandler(newTestAgentGateway(&testConfigStore{providerStore: providerFixtures("openai", "anthropic"),
		routeStore: &testRouteStore{items: map[string]*routecore.RouteConfig{
			"chat-prod": mustRouteConfig(t, llmroutepkg.LLMRoute{
				RouteMetadata: llmroutepkg.RouteMetadata{
					ID:        "chat-prod",
					Protocol:  llmroutepkg.RouteProtocolOpenAI,
					CreatedAt: createdAt,
					UpdatedAt: updatedAt,
				},
				TargetPolicy: &llmroutepkg.RouteModelPolicy{
					DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "openai", UpstreamModel: "gpt-4.1"}},
				},
			}),
		}, tags: map[string]string{"chat-prod": defaultLLMRouteTag}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	updateBody, err := json.Marshal(llmroutepkg.LLMRoute{
		RouteMetadata: llmroutepkg.RouteMetadata{Protocol: llmroutepkg.RouteProtocolOpenAI},
		TargetPolicy: &llmroutepkg.RouteModelPolicy{
			DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "anthropic", UpstreamModel: "gpt-4.1"}},
		},
	})
	if err != nil {
		t.Fatalf("marshal route update: %v", err)
	}

	updateReq := httptest.NewRequest(http.MethodPut, "/admin/llm/routes/chat-prod", bytes.NewReader(updateBody))
	updateReq.Header.Set("Authorization", "Bearer "+token)
	updateRec := httptest.NewRecorder()
	handler.ServeHTTP(updateRec, updateReq)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("unexpected update status: got %d want %d", updateRec.Code, http.StatusOK)
	}

	var updated LLMRouteView
	if err := json.NewDecoder(updateRec.Body).Decode(&updated); err != nil {
		t.Fatalf("decode updated route: %v", err)
	}
	if !updated.CreatedAt.Equal(createdAt) {
		t.Fatalf("updated CreatedAt = %v, want %v", updated.CreatedAt, createdAt)
	}
	if !updated.UpdatedAt.After(updatedAt) {
		t.Fatalf("updated UpdatedAt = %v, want after %v", updated.UpdatedAt, updatedAt)
	}
}

func TestLLMRouteCreateRejectsClientManagedTimestamps(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		routeStore: &testRouteStore{items: map[string]*routecore.RouteConfig{}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	body, err := json.Marshal(llmroutepkg.LLMRoute{
		RouteMetadata: llmroutepkg.RouteMetadata{
			ID:        "chat-prod",
			Protocol:  llmroutepkg.RouteProtocolOpenAI,
			CreatedAt: time.Now().UTC(),
		},
		TargetPolicy: &llmroutepkg.RouteModelPolicy{
			DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "openai", UpstreamModel: "gpt-4.1"}},
		},
	})
	if err != nil {
		t.Fatalf("marshal route: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/llm/routes", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unexpected create status: got %d want %d", rec.Code, http.StatusBadRequest)
	}
}

// TestMCPRouteAutoIDIsSlashFreeAndAddressable guards the route-id contract: an
// auto-generated id (derived from the path prefix) must be slash-free so it is
// addressable as a single Admin API path segment. A slash-bearing id would 404
// on GET/DELETE because the Go ServeMux "{id}" wildcard only matches one
// segment.
func TestMCPRouteAutoIDIsSlashFreeAndAddressable(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		connectorStore: &testConnectorStore{items: map[string]*connectorpkg.ConnectorConfig{"svc-main": {ID: "svc-main", Name: "tools", Type: "mcp", MCP: &connectormcp.Config{Transport: connectormcp.TransportStdio, Command: "unused"}}}},
		routeStore:     &testMCPRouteStore{items: map[string]*routecore.RouteConfig{}},
		agentStore:     newAgentConfigStore(),
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	createBody, err := json.Marshal(mcproute.MCPRoute{
		RouteMetadata: mcproute.RouteMetadata{
			MatchPolicy: mcproute.RouteMatch{PathPrefix: "/mcp/foo"},
		},
		ConnectorID: "svc-main",
	})
	if err != nil {
		t.Fatalf("marshal mcp route: %v", err)
	}

	createReq := httptest.NewRequest(http.MethodPost, "/admin/mcp/routes", bytes.NewReader(createBody))
	createReq.Header.Set("Authorization", "Bearer "+token)
	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("unexpected create status: got %d want %d", createRec.Code, http.StatusCreated)
	}

	var created MCPRouteView
	if err := json.NewDecoder(createRec.Body).Decode(&created); err != nil {
		t.Fatalf("decode created mcp route: %v", err)
	}
	if strings.ContainsAny(created.ID, "/\\") {
		t.Fatalf("auto-generated route id must be slash-free: %q", created.ID)
	}
	if created.ID != "mcp:svc-main:mcp-foo" {
		t.Fatalf("unexpected auto-generated route id: %q", created.ID)
	}

	// GET and DELETE with the generated id must resolve through the "{id}"
	// pattern, not 404.
	getReq := httptest.NewRequest(http.MethodGet, "/admin/mcp/routes/"+created.ID, nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("unexpected get status: got %d want %d", getRec.Code, http.StatusOK)
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/admin/mcp/routes/"+created.ID, nil)
	delReq.Header.Set("Authorization", "Bearer "+token)
	delRec := httptest.NewRecorder()
	handler.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("unexpected delete status: got %d want %d", delRec.Code, http.StatusOK)
	}
}

// TestMCPRouteCreateRejectsSlashID ensures an explicitly supplied slash-bearing
// route id is rejected rather than silently creating an unaddressable route.
func TestMCPRouteCreateRejectsSlashID(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		routeStore: &testMCPRouteStore{items: map[string]*routecore.RouteConfig{}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	createBody, err := json.Marshal(mcproute.MCPRoute{
		RouteMetadata: mcproute.RouteMetadata{
			ID:          "mcp/with/slash",
			MatchPolicy: mcproute.RouteMatch{PathPrefix: "/mcp"},
		},
		ConnectorID: "svc-main",
	})
	if err != nil {
		t.Fatalf("marshal mcp route: %v", err)
	}

	createReq := httptest.NewRequest(http.MethodPost, "/admin/mcp/routes", bytes.NewReader(createBody))
	createReq.Header.Set("Authorization", "Bearer "+token)
	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusBadRequest {
		t.Fatalf("expected slash id to be rejected with 400, got status %d", createRec.Code)
	}
}

func TestMCPRouteCRUD(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		connectorStore: &testConnectorStore{items: map[string]*connectorpkg.ConnectorConfig{"svc-main": {ID: "svc-main", Name: "tools", Type: "mcp", MCP: &connectormcp.Config{Transport: connectormcp.TransportStdio, Command: "unused"}}}},
		routeStore:     &testMCPRouteStore{items: map[string]*routecore.RouteConfig{}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	createBody, err := json.Marshal(mcproute.MCPRoute{
		RouteMetadata: mcproute.RouteMetadata{
			ID:          "mcp-route-1",
			MatchPolicy: mcproute.RouteMatch{PathPrefix: "/mcp"},
		},
		ConnectorID: "svc-main",
	})
	if err != nil {
		t.Fatalf("marshal mcp route: %v", err)
	}

	createReq := httptest.NewRequest(http.MethodPost, "/admin/mcp/routes", bytes.NewReader(createBody))
	createReq.Header.Set("Authorization", "Bearer "+token)
	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("unexpected create status: got %d want %d", createRec.Code, http.StatusCreated)
	}

	var created MCPRouteView
	if err := json.NewDecoder(createRec.Body).Decode(&created); err != nil {
		t.Fatalf("decode created mcp route: %v", err)
	}
	if created.ID != "mcp-route-1" || created.ConnectorID != "svc-main" {
		t.Fatalf("unexpected created route: %#v", created)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/admin/mcp/routes/mcp-route-1", nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("unexpected get status: got %d want %d", getRec.Code, http.StatusOK)
	}
}

func TestListMCPRoutes(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		routeStore: &testMCPRouteStore{items: map[string]*routecore.RouteConfig{
			"mcp-route-1": mustMCPRouteConfig(t, mcproute.MCPRoute{
				RouteMetadata: mcproute.RouteMetadata{
					ID:          "mcp-route-1",
					MatchPolicy: mcproute.RouteMatch{PathPrefix: "/mcp"},
				},
				ConnectorID: "svc-main",
			}),
		}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/mcp/routes", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status: got %d want %d", rec.Code, http.StatusOK)
	}

	var resp struct {
		Items []MCPRouteView `json:"items"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].ID != "mcp-route-1" {
		t.Fatalf("unexpected items: %#v", resp.Items)
	}
}

func TestListRoutesExcludesMCPRoutesFromSharedStore(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: providerFixtures("openai-main"),
		routeStore: &testRouteStore{items: map[string]*routecore.RouteConfig{
			"chat-prod": mustRouteConfig(t, llmroutepkg.LLMRoute{
				RouteMetadata: llmroutepkg.RouteMetadata{
					ID:          "chat-prod",
					Protocol:    llmroutepkg.RouteProtocolOpenAI,
					MatchPolicy: llmroutepkg.RouteMatchPolicy{PathPrefix: "/v1"},
				},
				TargetPolicy: &llmroutepkg.RouteModelPolicy{
					DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "openai-main", UpstreamModel: "gpt-4.1"}},
				},
			}),
			"mcp-route-1": mustMCPRouteConfig(t, mcproute.MCPRoute{
				RouteMetadata: mcproute.RouteMetadata{
					ID:          "mcp-route-1",
					MatchPolicy: mcproute.RouteMatch{PathPrefix: "/mcp"},
				},
				ConnectorID: "svc-main",
			}),
		}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/llm/routes", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status: got %d want %d", rec.Code, http.StatusOK)
	}

	var resp struct {
		Items []LLMRouteView `json:"items"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].ID != "chat-prod" {
		t.Fatalf("unexpected items: %#v", resp.Items)
	}
}

func TestListMCPRoutesExcludesLLMRoutesFromSharedStore(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: providerFixtures("openai-main"),
		routeStore: &testRouteStore{items: map[string]*routecore.RouteConfig{
			"chat-prod": mustRouteConfig(t, llmroutepkg.LLMRoute{
				RouteMetadata: llmroutepkg.RouteMetadata{
					ID:          "chat-prod",
					Protocol:    llmroutepkg.RouteProtocolOpenAI,
					MatchPolicy: llmroutepkg.RouteMatchPolicy{PathPrefix: "/v1"},
				},
				TargetPolicy: &llmroutepkg.RouteModelPolicy{
					DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "openai-main", UpstreamModel: "gpt-4.1"}},
				},
			}),
			"mcp-route-1": mustMCPRouteConfig(t, mcproute.MCPRoute{
				RouteMetadata: mcproute.RouteMetadata{
					ID:          "mcp-route-1",
					MatchPolicy: mcproute.RouteMatch{PathPrefix: "/mcp"},
				},
				ConnectorID: "svc-main",
			}),
		}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/mcp/routes", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status: got %d want %d", rec.Code, http.StatusOK)
	}

	var resp struct {
		Items []MCPRouteView `json:"items"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].ID != "mcp-route-1" {
		t.Fatalf("unexpected items: %#v", resp.Items)
	}
}

func TestGetMCPDispatcherRuntime(t *testing.T) {
	agentGateway := newTestAgentGateway(&testConfigStore{}, nil, nil, nil, nil)
	registry := agentGateway.MCPRuntimeRegistry()
	routeID := "mcp:test"
	_, finish := registry.BeginRequest(context.Background(), routeID, "req-1", "tools/call", "progress-1")
	defer finish(nil)
	total := float64(10)
	registry.StoreProgress(routeID, "progress-1", 3, &total, "working")

	handler := NewHandler(agentGateway, nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/mcp/runtime", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status: got %d want %d", rec.Code, http.StatusOK)
	}

	var resp MCPDispatcherRuntimeView
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode runtime response: %v", err)
	}
	if len(resp.InFlight) != 1 || resp.InFlight[0].RequestKey != mcptracking.RouteRequestKey(routeID, "req-1") {
		t.Fatalf("unexpected in-flight payload: %#v", resp.InFlight)
	}
	if len(resp.Progress) != 1 || resp.Progress[0].Progress != 3 {
		t.Fatalf("unexpected progress payload: %#v", resp.Progress)
	}
}

func TestListMCPDispatcherHistory(t *testing.T) {
	agentGateway := newTestAgentGateway(&testConfigStore{}, nil, nil, nil, nil)
	registry := agentGateway.MCPRuntimeRegistry()

	// add two completed requests on different routes
	_, finishA := registry.BeginRequest(context.Background(), "route-a", "req-1", "tools/call", nil)
	finishA(nil)
	_, finishB := registry.BeginRequest(context.Background(), "route-b", "req-2", "ping", nil)
	finishB(nil)

	handler := NewHandler(agentGateway, nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	// no filter: both entries
	req := httptest.NewRequest(http.MethodGet, "/admin/mcp/runtime/history", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status: got %d want %d", rec.Code, http.StatusOK)
	}
	var resp struct {
		Items []mcptracking.CompletedRequest `json:"items"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode history response: %v", err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("expected 2 history items, got %d", len(resp.Items))
	}

	// route_id filter: only route-a
	req2 := httptest.NewRequest(http.MethodGet, "/admin/mcp/runtime/history?route_id=route-a", nil)
	req2.Header.Set("Authorization", "Bearer "+token)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("unexpected status: got %d want %d", rec2.Code, http.StatusOK)
	}
	var resp2 struct {
		Items []mcptracking.CompletedRequest `json:"items"`
	}
	if err := json.NewDecoder(rec2.Body).Decode(&resp2); err != nil {
		t.Fatalf("decode filtered history response: %v", err)
	}
	if len(resp2.Items) != 1 || resp2.Items[0].RouteID != "route-a" {
		t.Fatalf("expected 1 item for route-a, got %#v", resp2.Items)
	}
}

func TestConnectorEndpointsRequireSharedManager(t *testing.T) {
	handler := NewHandler(nil, nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/connectors", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unexpected status: got %d want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if !strings.Contains(rec.Body.String(), "mcp service manager is not configured") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/admin/connectors/svc-1/capabilities", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unexpected status: got %d want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if !strings.Contains(rec.Body.String(), "mcp service manager is not configured") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

func TestVirtualKeyCRUD(t *testing.T) {
	creator, err := configstoresqlite.Open(t.Context(), configstoresqlite.Config{SQLitePath: t.TempDir() + "/config.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = creator.Close() })
	backend := configstore.NewBackend(creator)
	if err := configstoreschema.RegisterDefaultStores(backend); err != nil {
		t.Fatal(err)
	}
	g := newTestAgentGateway(backend, nil, nil, nil, nil, disabledAdminProviders("openai"))
	t.Cleanup(g.Close)
	route := mustRouteConfig(t, llmroutepkg.LLMRoute{
		RouteMetadata: llmroutepkg.RouteMetadata{ID: "chat-prod", Protocol: routecore.RouteProtocolOpenAI},
		TargetPolicy: &llmroutepkg.RouteModelPolicy{ModelTargets: []llmroutepkg.RouteModelTarget{
			{Kind: "provider-model", ProviderID: "openai", UpstreamModel: "gpt-4.1"},
		}},
	})
	if err := g.RouteConfigManager().Create(t.Context(), *route, ""); err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(g, nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	body, err := json.Marshal(virtualkeypkg.VirtualKey{
		ID:              "vk-test",
		Tag:             "admin",
		AllowedRouteIDs: []string{"chat-prod"},
		RateLimits: &virtualkeypkg.VirtualKeyRateLimits{
			LLM: &virtualkeypkg.RateLimit{RequestsPerMinute: 60, Burst: 10},
		},
	})
	if err != nil {
		t.Fatalf("marshal virtual key: %v", err)
	}

	createReq := httptest.NewRequest(http.MethodPost, "/admin/virtual_keys", bytes.NewReader(body))
	createReq.Header.Set("Authorization", "Bearer "+token)
	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("unexpected create status: got %d want %d", createRec.Code, http.StatusCreated)
	}

	var created virtualkeypkg.VirtualKey
	if err := json.NewDecoder(createRec.Body).Decode(&created); err != nil {
		t.Fatalf("decode created virtual key: %v", err)
	}
	if created.Key == "" {
		t.Fatal("created virtual key is empty")
	}
	if !strings.HasPrefix(created.Key, virtualkeypkg.GeneratedKeyPrefix) {
		t.Fatalf("created virtual key = %q, want prefix %q", created.Key, virtualkeypkg.GeneratedKeyPrefix)
	}
	if created.ID != "vk-test" {
		t.Fatalf("created virtual key id = %q, want vk-test", created.ID)
	}
	if created.CreatedAt.IsZero() {
		t.Fatal("created virtual key CreatedAt is zero")
	}
	if created.UpdatedAt.IsZero() {
		t.Fatal("created virtual key UpdatedAt is zero")
	}

	getReq := httptest.NewRequest(http.MethodGet, "/admin/virtual_keys/"+created.ID, nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("unexpected get status: got %d want %d", getRec.Code, http.StatusOK)
	}

	var got VirtualKeyView
	if err := json.NewDecoder(getRec.Body).Decode(&got); err != nil {
		t.Fatalf("decode virtual key: %v", err)
	}
	if got.Key != created.Key {
		t.Fatalf("unexpected virtual key: got %q want %q", got.Key, created.Key)
	}
	if got.ID != created.ID {
		t.Fatalf("unexpected virtual key id: got %q want %q", got.ID, created.ID)
	}
	if len(got.AllowedRouteIDs) != 1 || got.AllowedRouteIDs[0] != "chat-prod" {
		t.Fatalf("unexpected allowed routes: %#v", got.AllowedRouteIDs)
	}
	if got.RateLimits == nil || got.RateLimits.LLM == nil ||
		got.RateLimits.LLM.RequestsPerMinute != 60 || got.RateLimits.LLM.Burst != 10 {
		t.Fatalf("unexpected rate limits: %#v", got.RateLimits)
	}
	if got.Source != "store" || got.ReadOnly {
		t.Fatalf("unexpected virtual key metadata: %#v", got)
	}
	if got.CreatedAt.IsZero() {
		t.Fatal("got virtual key CreatedAt is zero")
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("got virtual key UpdatedAt is zero")
	}
	if !got.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("got CreatedAt = %v, want %v", got.CreatedAt, created.CreatedAt)
	}

	request := func(method, path, body string, status int) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("%s %s = %d, want %d", method, path, rec.Code, status)
		}
	}
	const path = "/admin/virtual_keys/vk-test"
	request(http.MethodPost, "/admin/virtual_keys", `{"id":"typo","allowed_route_id":["chat-prod"]}`, http.StatusBadRequest)
	request(http.MethodPost, "/admin/virtual_keys", `{"id":"typo","allowed_route_ids":["chat-prod"],"ALLOWED_ROUTE_IDS":[]}`, http.StatusBadRequest)
	request(http.MethodGet, "/admin/virtual_keys/typo", "", http.StatusNotFound)
	for _, body := range []string{
		`null`, `{"allowed_route_id":["chat-prod"]}`, `{"route_grants_required":true}`,
		`{"allowed_route_ids":["chat-prod"],"Allowed_Route_Ids":null}`,
		`{"rate_limits":{"llm":{"requests_per_minute":60,"burst":1},"LLM":null}}`,
	} {
		request(http.MethodPut, path, body, http.StatusBadRequest)
	}
	if key, err := g.VirtualKeyManager().GetByKey(t.Context(), created.Key); err != nil || key.ValidateForRoute("chat-prod") != nil || key.ValidateForRoute("other") == nil {
		t.Fatalf("invalid replacement changed the key's route grants: %v", err)
	}
	request(http.MethodDelete, "/admin/llm/routes/chat-prod", "", http.StatusOK)
	revoked, err := g.VirtualKeyManager().GetByKey(t.Context(), created.Key)
	if err != nil || !revoked.Disabled || !revoked.RouteGrantRequired || len(revoked.AllowedRouteIDs) != 0 {
		t.Fatalf("route deletion did not revoke the key: %v", err)
	}
	for _, cold := range []bool{false, true} {
		if cold {
			g.VirtualKeyManager().Reset()
		}
		request(http.MethodPost, "/admin/virtual_keys", `{"id":"vk-test"}`, http.StatusConflict)
	}
	request(http.MethodPost, path+"/enable", "", http.StatusBadRequest)
	request(http.MethodPut, path, `{"disabled":true,"route_grant_required":false}`, http.StatusOK)
	request(http.MethodPut, path, `{"disabled":false,"allowed_route_ids":[]}`, http.StatusBadRequest)
	request(http.MethodPut, path, `{"allowed_route_ids":["chat-prod"]}`, http.StatusBadRequest)
	request(http.MethodPost, "/admin/virtual_keys", `{"id":"stale","allowed_route_ids":["chat-prod"]}`, http.StatusBadRequest)
	if err := g.RouteConfigManager().Create(t.Context(), *route, ""); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPost, path+"/enable", "", http.StatusBadRequest)
	request(http.MethodPut, path, `{"disabled":true,"allowed_route_ids":["chat-prod"]}`, http.StatusOK)
	request(http.MethodPost, path+"/enable", "", http.StatusOK)
	if key, err := g.VirtualKeyManager().GetByKey(t.Context(), created.Key); err != nil || key.ValidateForRoute("chat-prod") != nil || key.ValidateForRoute("other") == nil {
		t.Fatalf("explicit grant failed: %v", err)
	}
}

func TestVirtualKeyCreateRejectsClientManagedTimestamps(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		virtualKeyStore: &testVirtualKeyStore{items: map[string]*virtualkeypkg.VirtualKey{}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	body, err := json.Marshal(virtualkeypkg.VirtualKey{
		ID:        "vk-test",
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("marshal virtual key: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/virtual_keys", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unexpected create status: got %d want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestVirtualKeyCreateRejectsInvalidOrUnknownRateLimits(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		virtualKeyStore: &testVirtualKeyStore{items: map[string]*virtualkeypkg.VirtualKey{}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	for _, body := range []string{
		`{"id":"vk-invalid","rate_limits":{"llm":{"requests_per_minute":0,"burst":1}}}`,
		`{"id":"vk-unknown","rate_limits":{"lmm":{"requests_per_minute":1,"burst":1}}}`,
		`{"id":"vk-setting","rate_limits":{"llm":{"requests_per_minute":1,"brust":1}}}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/admin/virtual_keys", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s: status = %d, want %d; response=%s", body, rec.Code, http.StatusBadRequest, rec.Body.String())
		}
	}

	store := &testVirtualKeyStore{items: map[string]*virtualkeypkg.VirtualKey{
		"vk-existing": {ID: "vk-existing", Key: "secret"},
	}}
	updateHandler := NewHandler(newTestAgentGateway(&testConfigStore{
		virtualKeyStore: store,
	}, nil, nil, nil, nil), nil)
	updateToken := loginForTest(t, updateHandler, "admin", "secret-pass")
	req := httptest.NewRequest(http.MethodPut, "/admin/virtual_keys/vk-existing",
		strings.NewReader(`{"id":"vk-existing","rate_limits":{"agent":{"requests_per_minute":1,"burst":0}}}`))
	req.Header.Set("Authorization", "Bearer "+updateToken)
	rec := httptest.NewRecorder()
	updateHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update status = %d, want %d; response=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestProviderCRUD(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: &testProviderConfigStore{items: map[string]*provider.ProviderConfig{}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	body, err := json.Marshal(provider.ProviderConfig{
		Id:           "openai-main",
		ProviderType: "openai",
		BaseURL:      "https://api.openai.com/v1",
		DefaultModel: "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("marshal provider config: %v", err)
	}

	createReq := httptest.NewRequest(http.MethodPost, "/admin/llm/providers", bytes.NewReader(body))
	createReq.Header.Set("Authorization", "Bearer "+token)
	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("unexpected create status: got %d want %d", createRec.Code, http.StatusCreated)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/admin/llm/providers/openai-main", nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("unexpected get status: got %d want %d", getRec.Code, http.StatusOK)
	}

	var got ProviderView
	if err := json.NewDecoder(getRec.Body).Decode(&got); err != nil {
		t.Fatalf("decode provider: %v", err)
	}
	if got.Id != "openai-main" {
		t.Fatalf("unexpected provider id: got %q want %q", got.Id, "openai-main")
	}
	if got.ProviderType != "openai" {
		t.Fatalf("unexpected provider_type: got %q want %q", got.ProviderType, "openai")
	}
	if got.Source != "store" || got.ReadOnly {
		t.Fatalf("unexpected provider metadata: %#v", got)
	}
}

func TestProviderEnableDisable(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: &testProviderConfigStore{items: map[string]*provider.ProviderConfig{
			"openai-main": {Id: "openai-main", ProviderType: "openai"},
		}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	disableReq := httptest.NewRequest(http.MethodPost, "/admin/llm/providers/openai-main/disable", nil)
	disableReq.Header.Set("Authorization", "Bearer "+token)
	disableRec := httptest.NewRecorder()
	handler.ServeHTTP(disableRec, disableReq)
	if disableRec.Code != http.StatusOK {
		t.Fatalf("disable status = %d, want %d", disableRec.Code, http.StatusOK)
	}

	var disabled ProviderView
	if err := json.NewDecoder(disableRec.Body).Decode(&disabled); err != nil {
		t.Fatalf("decode disabled provider: %v", err)
	}
	if !disabled.Disabled {
		t.Fatal("provider disabled = false, want true")
	}

	enableReq := httptest.NewRequest(http.MethodPost, "/admin/llm/providers/openai-main/enable", nil)
	enableReq.Header.Set("Authorization", "Bearer "+token)
	enableRec := httptest.NewRecorder()
	handler.ServeHTTP(enableRec, enableReq)
	if enableRec.Code != http.StatusOK {
		t.Fatalf("enable status = %d, want %d", enableRec.Code, http.StatusOK)
	}

	var enabled ProviderView
	if err := json.NewDecoder(enableRec.Body).Decode(&enabled); err != nil {
		t.Fatalf("decode enabled provider: %v", err)
	}
	if enabled.Disabled {
		t.Fatal("provider disabled = true, want false")
	}
}

func TestProviderTypeList(t *testing.T) {
	const providerType = "test-admin-provider-name"
	provider.RegisterProviderFactory(providerType, func(cfg provider.ProviderConfig) (provider.Provider, error) {
		return &stubAdminProvider{cfg: cfg}, nil
	})
	handler := NewHandler(nil, nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	listReq := httptest.NewRequest(http.MethodGet, "/admin/llm/provider_types", nil)
	listReq.Header.Set("Authorization", "Bearer "+token)
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status = %d, want %d", listRec.Code, http.StatusOK)
	}

	var listed struct {
		Items []ProviderTypeView `json:"items"`
	}
	if err := json.NewDecoder(listRec.Body).Decode(&listed); err != nil {
		t.Fatalf("decode provider types: %v", err)
	}
	found := false
	for _, item := range listed.Items {
		if item.ProviderType != providerType {
			continue
		}
		found = true
		if !item.Enabled {
			t.Fatal("provider type enabled = false, want true")
		}
	}
	if !found {
		t.Fatalf("provider type %q not listed", providerType)
	}
}

func TestLLMApiHandlerTypeList(t *testing.T) {
	const handlerType = "test-admin-llm-api-handler"
	dispatcherpkg.RegisterLLMApiHandlerType(handlerType)
	handler := NewHandler(nil, nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	listReq := httptest.NewRequest(http.MethodGet, "/admin/llm/api_handler_types", nil)
	listReq.Header.Set("Authorization", "Bearer "+token)
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status = %d, want %d", listRec.Code, http.StatusOK)
	}

	var listed struct {
		Items []LLMApiHandlerTypeView `json:"items"`
	}
	if err := json.NewDecoder(listRec.Body).Decode(&listed); err != nil {
		t.Fatalf("decode llm api handler types: %v", err)
	}
	found := false
	for _, item := range listed.Items {
		if item.LLMApiHandlerType != handlerType {
			continue
		}
		found = true
	}
	if !found {
		t.Fatalf("llm api handler type %q not listed", handlerType)
	}
}

func TestLLMRouteEnableDisable(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{providerStore: providerFixtures("openai"),
		routeStore: &testRouteStore{items: map[string]*routecore.RouteConfig{
			"chat-prod": mustRouteConfig(t, llmroutepkg.LLMRoute{
				RouteMetadata: llmroutepkg.RouteMetadata{ID: "chat-prod", Protocol: llmroutepkg.RouteProtocolOpenAI},
				TargetPolicy: &llmroutepkg.RouteModelPolicy{
					DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "openai", UpstreamModel: "gpt-4.1"}},
				},
			}),
		}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	disableReq := httptest.NewRequest(http.MethodPost, "/admin/llm/routes/chat-prod/disable", nil)
	disableReq.Header.Set("Authorization", "Bearer "+token)
	disableRec := httptest.NewRecorder()
	handler.ServeHTTP(disableRec, disableReq)
	if disableRec.Code != http.StatusOK {
		t.Fatalf("disable status = %d, want %d", disableRec.Code, http.StatusOK)
	}

	var disabled LLMRouteView
	if err := json.NewDecoder(disableRec.Body).Decode(&disabled); err != nil {
		t.Fatalf("decode disabled route: %v", err)
	}
	if !disabled.Disabled {
		t.Fatal("route disabled = false, want true")
	}

	enableReq := httptest.NewRequest(http.MethodPost, "/admin/llm/routes/chat-prod/enable", nil)
	enableReq.Header.Set("Authorization", "Bearer "+token)
	enableRec := httptest.NewRecorder()
	handler.ServeHTTP(enableRec, enableReq)
	if enableRec.Code != http.StatusOK {
		t.Fatalf("enable status = %d, want %d", enableRec.Code, http.StatusOK)
	}

	var enabled LLMRouteView
	if err := json.NewDecoder(enableRec.Body).Decode(&enabled); err != nil {
		t.Fatalf("decode enabled route: %v", err)
	}
	if enabled.Disabled {
		t.Fatal("route disabled = true, want false")
	}
}

func TestVirtualKeyUpdateAfterConcurrentDelete(t *testing.T) {
	store := &testVirtualKeyStore{items: map[string]*virtualkeypkg.VirtualKey{
		"vk": {ID: "vk", Key: "k"},
	}}
	var keys *virtualkeypkg.VirtualKeyManager
	keys = virtualkeypkg.NewVirtualKeyManager(store, func(ctx context.Context, _ configmgr.MutationAction, id string, _ *virtualkeypkg.VirtualKey, apply func(context.Context) error) error {
		// A delete wins the race before the update acquires its mutation lock.
		if err := keys.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
		return apply(ctx)
	})
	h := Handler{virtualKeyManager: keys}
	req := httptest.NewRequest(http.MethodPut, "/admin/virtual_keys/vk", strings.NewReader(`{"disabled":true}`))
	req.SetPathValue("id", "vk")
	rec := httptest.NewRecorder()
	h.handleUpdateVirtualKey(rec, req)
	if rec.Code != http.StatusNotFound || store.items["vk"] != nil {
		t.Fatalf("update after deletion returned %d, want 404 and no key", rec.Code)
	}
}

func TestVirtualKeyEnableCannotReplayRevokedGrant(t *testing.T) {
	store := &testVirtualKeyStore{items: map[string]*virtualkeypkg.VirtualKey{
		"vk": {ID: "vk", Key: "k", Disabled: true, AllowedRouteIDs: []string{"route"}},
	}}
	// Simulate deletion and reuse of the route ID just before the enable
	// operation acquires the coordinator. The route ID is valid again.
	var keys *virtualkeypkg.VirtualKeyManager
	keys = virtualkeypkg.NewVirtualKeyManager(store, func(ctx context.Context, _ configmgr.MutationAction, _ string, _ *virtualkeypkg.VirtualKey, apply func(context.Context) error) error {
		if err := keys.RevokeRouteGrants(ctx, "route", func(revoke virtualkeypkg.RouteGrantRevoker) error {
			return revoke(store, func() error { return nil })
		}); err != nil {
			t.Fatal(err)
		}
		return apply(ctx)
	})
	h := Handler{virtualKeyManager: keys}
	req := httptest.NewRequest(http.MethodPost, "/admin/virtual_keys/vk/enable", nil)
	req.SetPathValue("id", "vk")
	rec := httptest.NewRecorder()
	h.handleEnableVirtualKey(rec, req)
	got := store.items["vk"]
	if rec.Code != http.StatusBadRequest || !got.Disabled || !got.RouteGrantRequired || len(got.AllowedRouteIDs) != 0 {
		t.Fatalf("enable replayed a revoked grant: status=%d grants=%v", rec.Code, got.AllowedRouteIDs)
	}
}

func TestVirtualKeyEnableDisable(t *testing.T) {
	createdAt := time.Now().UTC().Add(-time.Hour).Round(0)
	updatedAt := createdAt
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		virtualKeyStore: &testVirtualKeyStore{items: map[string]*virtualkeypkg.VirtualKey{
			"vk-test": {ID: "vk-test", Key: "lk-test", Tag: "admin", CreatedAt: createdAt, UpdatedAt: updatedAt},
		}},
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	disableReq := httptest.NewRequest(http.MethodPost, "/admin/virtual_keys/vk-test/disable", nil)
	disableReq.Header.Set("Authorization", "Bearer "+token)
	disableRec := httptest.NewRecorder()
	handler.ServeHTTP(disableRec, disableReq)
	if disableRec.Code != http.StatusOK {
		t.Fatalf("disable status = %d, want %d", disableRec.Code, http.StatusOK)
	}

	var disabled VirtualKeyView
	if err := json.NewDecoder(disableRec.Body).Decode(&disabled); err != nil {
		t.Fatalf("decode disabled virtual key: %v", err)
	}
	if !disabled.Disabled {
		t.Fatal("virtual key disabled = false, want true")
	}
	if !disabled.CreatedAt.Equal(createdAt) {
		t.Fatalf("disabled CreatedAt = %v, want %v", disabled.CreatedAt, createdAt)
	}
	if !disabled.UpdatedAt.After(updatedAt) {
		t.Fatalf("disabled UpdatedAt = %v, want after %v", disabled.UpdatedAt, updatedAt)
	}
	firstUpdatedAt := disabled.UpdatedAt

	enableReq := httptest.NewRequest(http.MethodPost, "/admin/virtual_keys/vk-test/enable", nil)
	enableReq.Header.Set("Authorization", "Bearer "+token)
	enableRec := httptest.NewRecorder()
	handler.ServeHTTP(enableRec, enableReq)
	if enableRec.Code != http.StatusOK {
		t.Fatalf("enable status = %d, want %d", enableRec.Code, http.StatusOK)
	}

	var enabled VirtualKeyView
	if err := json.NewDecoder(enableRec.Body).Decode(&enabled); err != nil {
		t.Fatalf("decode enabled virtual key: %v", err)
	}
	if enabled.Disabled {
		t.Fatal("virtual key disabled = true, want false")
	}
	if !enabled.CreatedAt.Equal(createdAt) {
		t.Fatalf("enabled CreatedAt = %v, want %v", enabled.CreatedAt, createdAt)
	}
	if !enabled.UpdatedAt.After(firstUpdatedAt) {
		t.Fatalf("enabled UpdatedAt = %v, want after %v", enabled.UpdatedAt, firstUpdatedAt)
	}
}

func TestProviderGetMarksStaticProviderAsReadOnly(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: &testProviderConfigStore{items: map[string]*provider.ProviderConfig{
			"openai-main": {Id: "openai-main", ProviderType: "openai", BaseURL: "https://dynamic.example"},
		}},
	}, nil, nil, nil, nil, map[string]provider.Provider{
		"openai-main": &stubAdminProvider{cfg: provider.ProviderConfig{Id: "openai-main", ProviderType: "openai", BaseURL: "https://static.example"}},
	}), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/llm/providers/openai-main", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected get status: got %d want %d", rec.Code, http.StatusOK)
	}

	var got ProviderView
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode provider: %v", err)
	}
	if got.BaseURL != "https://static.example" {
		t.Fatalf("base_url = %q, want https://static.example", got.BaseURL)
	}
	if got.Source != "caddyfile" || !got.ReadOnly {
		t.Fatalf("unexpected provider metadata: %#v", got)
	}
}

func TestProviderListMarksStaticProvidersAsReadOnly(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: &testProviderConfigStore{items: map[string]*provider.ProviderConfig{
			"openai-dynamic": {Id: "openai-dynamic", ProviderType: "openai"},
		}},
	}, nil, nil, nil, nil, map[string]provider.Provider{
		"anthropic-static": &stubAdminProvider{cfg: provider.ProviderConfig{Id: "anthropic-static", ProviderType: "anthropic"}},
	}), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/llm/providers", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected list status: got %d want %d", rec.Code, http.StatusOK)
	}

	var got struct {
		Items []ProviderView `json:"items"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode providers: %v", err)
	}
	if len(got.Items) != 2 {
		t.Fatalf("item count = %d, want 2", len(got.Items))
	}

	byID := map[string]ProviderView{}
	for _, item := range got.Items {
		byID[item.Id] = item
	}
	if byID["anthropic-static"].Source != "caddyfile" || !byID["anthropic-static"].ReadOnly {
		t.Fatalf("unexpected static provider metadata: %#v", byID["anthropic-static"])
	}
	if byID["openai-dynamic"].Source != "store" || byID["openai-dynamic"].ReadOnly {
		t.Fatalf("unexpected dynamic provider metadata: %#v", byID["openai-dynamic"])
	}
}

func TestCredentialListShowsOnlyManagedCredentials(t *testing.T) {
	credMgr := credential.NewManager(nil)
	agentGateway := gateway.NewAgentGateway()
	if err := agentGateway.Bootstrap(context.Background(), gateway.BootstrapOptions{
		ConfigStoreBackend: &testConfigStore{
			providerStore: &testProviderConfigStore{items: map[string]*provider.ProviderConfig{}},
		},
		CredentialManager: credMgr,
		StaticProviders: map[string]provider.Provider{
			"openai-static": &stubAdminProvider{cfg: provider.ProviderConfig{
				Id:           "openai-static",
				ProviderType: "openai",
				APIKey:       "static-key",
				BaseURL:      "https://static.example",
			}},
		},
	}); err != nil {
		t.Fatalf("bootstrap gateway: %v", err)
	}
	if err := credMgr.RegisterCredential(context.Background(), &credential.Credential{
		ID:           "cred-1",
		ProviderType: "openai",
		ProviderID:   "openai-static",
		Type:         credential.TypeAPIKey,
		Attributes:   map[string]string{"api_key": "managed-key"},
	}); err != nil {
		t.Fatalf("register managed credential: %v", err)
	}

	handler := NewHandler(agentGateway, nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/credentials", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected list status: got %d want %d", rec.Code, http.StatusOK)
	}

	var got struct {
		Items []CredentialView `json:"items"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode credentials: %v", err)
	}
	if len(got.Items) != 1 {
		t.Fatalf("item count = %d, want 1", len(got.Items))
	}
	if got.Items[0].ID != "cred-1" || got.Items[0].Attributes["api_key"] != "managed-key" || got.Items[0].ReadOnly {
		t.Fatalf("unexpected managed credential view: %#v", got.Items[0])
	}
}

func TestCredentialCreateUsesProviderID(t *testing.T) {
	credMgr := credential.NewManager(nil)
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: &testProviderConfigStore{items: map[string]*provider.ProviderConfig{
			"openai-main": {Id: "openai-main", ProviderType: "openai"},
		}},
	}, nil, nil, nil, nil), nil)
	handler.credentialManager = credMgr
	token := loginForTest(t, handler, "admin", "secret-pass")

	body, err := json.Marshal(map[string]any{
		"type":        credential.TypeAPIKey,
		"provider_id": "openai-main",
		"label":       "primary",
		"attributes": map[string]string{
			"api_key": "sk-test",
		},
	})
	if err != nil {
		t.Fatalf("marshal create request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/credentials", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("unexpected create status: got %d want %d", rec.Code, http.StatusCreated)
	}

	var got credential.Credential
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode created credential: %v", err)
	}
	if strings.TrimSpace(got.ID) == "" {
		t.Fatal("expected created credential response to include id")
	}
	if got.ProviderID != "openai-main" {
		t.Fatalf("unexpected provider_id: got %q want %q", got.ProviderID, "openai-main")
	}
	if got.ProviderType != "openai" {
		t.Fatalf("unexpected provider_type: got %q want %q", got.ProviderType, "openai")
	}
	if got.Label != "primary" {
		t.Fatalf("unexpected label: got %q want %q", got.Label, "primary")
	}
}

func TestCredentialCreateAcceptsHTTPAgentScopeWithoutProvider(t *testing.T) {
	credMgr := credential.NewManager(nil)
	handler := NewHandler(newTestAgentGateway(&testConfigStore{}, nil, nil, nil, nil), nil)
	handler.credentialManager = credMgr
	token := loginForTest(t, handler, "admin", "secret-pass")
	body, err := json.Marshal(map[string]any{
		"id": "remote-key", "type": credential.TypeAPIKey, "scope": "http-agent:remote",
		"attributes": map[string]string{"api_key": "secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/credentials", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	got := credMgr.GetCredential("remote-key")
	if got == nil || got.Scope != "http-agent:remote" || got.ProviderID != "" || got.ProviderType != "" {
		t.Fatalf("unexpected stored credential: %#v", got)
	}
}

func TestCredentialUpdateRejectsTypeChange(t *testing.T) {
	handler := &Handler{}
	existing := &credential.ManagedCredential{Credential: credential.Credential{
		ID: "remote-key", Type: credential.TypeAPIKey, Scope: "http-agent:remote",
	}}
	if _, err := handler.buildCredentialForUpdate(existing, credentialUpdateRequest{Type: credential.TypeOAuthToken}); err == nil || !strings.Contains(err.Error(), "credential type cannot be changed") {
		t.Fatalf("buildCredentialForUpdate() error = %v", err)
	}
	updated, err := handler.buildCredentialForUpdate(existing, credentialUpdateRequest{Type: credential.TypeAPIKey, Label: "updated"})
	if err != nil || updated.Type != credential.TypeAPIKey || updated.Label != "updated" {
		t.Fatalf("same-type update = %#v, %v", updated, err)
	}
}

func TestCredentialCreateRejectsUnknownProviderID(t *testing.T) {
	credMgr := credential.NewManager(nil)
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: &testProviderConfigStore{items: map[string]*provider.ProviderConfig{}},
	}, nil, nil, nil, nil), nil)
	handler.credentialManager = credMgr
	token := loginForTest(t, handler, "admin", "secret-pass")

	body, err := json.Marshal(map[string]any{
		"type":        credential.TypeAPIKey,
		"provider_id": "missing-provider",
		"attributes": map[string]string{
			"api_key": "sk-test",
		},
	})
	if err != nil {
		t.Fatalf("marshal create request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/credentials", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("unexpected create status: got %d want %d", rec.Code, http.StatusNotFound)
	}
}

func TestProviderCreateDoesNotSyncProviderConfigCredential(t *testing.T) {
	credMgr := credential.NewManager(nil)
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: &testProviderConfigStore{items: map[string]*provider.ProviderConfig{}},
	}, nil, nil, nil, nil), nil)
	handler.credentialManager = credMgr
	token := loginForTest(t, handler, "admin", "secret-pass")

	body, err := json.Marshal(map[string]any{
		"id":            "deepseek-test",
		"provider_type": "deepseek",
		"api_key":       "deepseek-key",
		"base_url":      "https://deepseek.example",
	})
	if err != nil {
		t.Fatalf("marshal create request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/llm/providers", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("unexpected create status: got %d want %d", rec.Code, http.StatusCreated)
	}

	if cred := credMgr.GetCredential("provider-config-api-key:deepseek-test"); cred != nil {
		t.Fatalf("provider config credential should not be synced, got %#v", cred)
	}
}

func TestProviderDeleteRejectsStaticProvider(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: &testProviderConfigStore{items: map[string]*provider.ProviderConfig{}},
	}, nil, nil, nil, nil, map[string]provider.Provider{
		"openai-main": &stubAdminProvider{cfg: provider.ProviderConfig{Id: "openai-main", ProviderType: "openai"}},
	}), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodDelete, "/admin/llm/providers/openai-main", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("unexpected delete status: got %d want %d", rec.Code, http.StatusConflict)
	}
}

func TestProviderDeleteRemovesProviderModelsForProvider(t *testing.T) {
	providerStore := &testProviderConfigStore{items: map[string]*provider.ProviderConfig{
		"openai-main":   {Id: "openai-main", ProviderType: "openai"},
		"deepseek-main": {Id: "deepseek-main", ProviderType: "deepseek"},
	}}
	modelStore := &testModelStore{items: map[string]*modelcatalog.ProviderModel{
		"openai-main\x00gpt-4.1": {
			ProviderID:    "openai-main",
			UpstreamModel: "gpt-4.1",
			Enabled:       true,
		},
		"openai-main\x00gpt-4.1-mini": {
			ProviderID:    "openai-main",
			UpstreamModel: "gpt-4.1-mini",
			Enabled:       true,
		},
		"deepseek-main\x00deepseek-v4-pro": {
			ProviderID:    "deepseek-main",
			UpstreamModel: "deepseek-v4-pro",
			Enabled:       true,
		},
	}}
	creator, err := configstoresqlite.Open(t.Context(), configstoresqlite.Config{SQLitePath: t.TempDir() + "/config.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	db, err := creator.Database().DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	backend := configstore.NewBackend(creator)
	if err := configstoreschema.RegisterDefaultStores(backend); err != nil {
		t.Fatal(err)
	}
	providers, _ := backend.Get(configstoreschema.StoreProviders)
	models, _ := backend.Get(configstoreschema.StoreProviderModels)
	for _, item := range providerStore.items {
		if err := providers.Create(t.Context(), item); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range modelStore.items {
		if err := models.Create(t.Context(), item); err != nil {
			t.Fatal(err)
		}
	}
	handler := NewHandler(newTestAgentGateway(backend, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodDelete, "/admin/llm/providers/openai-main", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected delete status: got %d want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if _, err := providers.Get(t.Context(), "openai-main"); !errors.Is(err, configstore.ErrNotFound) {
		t.Fatal("provider openai-main was not deleted")
	}
	if _, err := models.Get(t.Context(), "openai-main", "gpt-4.1"); !errors.Is(err, configstore.ErrNotFound) {
		t.Fatal("provider model openai-main/gpt-4.1 was not deleted")
	}
	if _, err := models.Get(t.Context(), "openai-main", "gpt-4.1-mini"); !errors.Is(err, configstore.ErrNotFound) {
		t.Fatal("provider model openai-main/gpt-4.1-mini was not deleted")
	}
	if _, err := models.Get(t.Context(), "deepseek-main", "deepseek-v4-pro"); err != nil {
		t.Fatal("provider model for another provider was deleted")
	}
}

func TestProviderDeleteRejectsRouteReferences(t *testing.T) {
	providerStore := &testProviderConfigStore{items: map[string]*provider.ProviderConfig{
		"openai-main": {Id: "openai-main", ProviderType: "openai"},
	}}
	modelStore := &testModelStore{items: map[string]*modelcatalog.ProviderModel{
		"openai-main\x00gpt-4.1": {
			ProviderID:    "openai-main",
			UpstreamModel: "gpt-4.1",
			Enabled:       true,
		},
	}}
	routeStore := &testRouteStore{items: map[string]*routecore.RouteConfig{
		"chat": mustRouteConfig(t, llmroutepkg.LLMRoute{
			RouteMetadata: llmroutepkg.RouteMetadata{
				ID:       "chat",
				Kind:     routecore.RouteKindLLM,
				Protocol: routecore.RouteProtocolOpenAI,
			},
			TargetPolicy: &llmroutepkg.RouteModelPolicy{
				DefaultModel: "gpt-4.1",
				ModelTargets: []llmroutepkg.RouteModelTarget{{
					Name: "gpt-4.1",
					Kind: "provider-model", ProviderID: "openai-main", UpstreamModel: "gpt-4.1",
				}},
			},
		}),
	}}
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		providerStore: providerStore,
		routeStore:    routeStore,
		modelStore:    modelStore,
	}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodDelete, "/admin/llm/providers/openai-main", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("unexpected delete status: got %d want %d body=%s", rec.Code, http.StatusConflict, rec.Body.String())
	}
	if _, ok := providerStore.items["openai-main"]; !ok {
		t.Fatal("referenced provider was deleted")
	}
	if _, ok := modelStore.items["openai-main\x00gpt-4.1"]; !ok {
		t.Fatal("provider model for referenced provider was deleted")
	}
	if !strings.Contains(rec.Body.String(), "chat") {
		t.Fatalf("response body %q does not mention referencing route", rec.Body.String())
	}
}

func TestProtectedRouteAllowsRequestsWithoutEmbeddedAdminAuth(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		virtualKeyStore: &testVirtualKeyStore{items: map[string]*virtualkeypkg.VirtualKey{}},
	}, nil, nil, nil, nil), nil)

	req := httptest.NewRequest(http.MethodGet, "/admin/virtual_keys", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected list status: got %d want %d", rec.Code, http.StatusOK)
	}
}

func TestCreateVirtualKeyDoesNotBindTagToSessionUser(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		virtualKeyStore: &testVirtualKeyStore{items: map[string]*virtualkeypkg.VirtualKey{}},
	}, nil, nil, nil, nil), nil)

	token := loginForTest(t, handler, "admin", "secret-pass")

	body, err := json.Marshal(virtualkeypkg.VirtualKey{
		ID:  "vk-tag-test",
		Tag: "someone-else",
	})
	if err != nil {
		t.Fatalf("marshal virtual key: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/virtual_keys", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("unexpected create status: got %d want %d", rec.Code, http.StatusCreated)
	}

	var created virtualkeypkg.VirtualKey
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatalf("decode created virtual key: %v", err)
	}
	if created.Tag != "someone-else" {
		t.Fatalf("created tag = %q, want someone-else", created.Tag)
	}
}

func TestListVirtualKeysFiltersByTag(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		virtualKeyStore: &testVirtualKeyStore{items: map[string]*virtualkeypkg.VirtualKey{
			"vk-admin": {ID: "vk-admin", Key: "lk-admin", Tag: "admin"},
			"vk-other": {ID: "vk-other", Key: "lk-other", Tag: "someone-else"},
		}},
	}, nil, nil, nil, nil), nil)

	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/virtual_keys?tag=someone-else", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected list status: got %d want %d", rec.Code, http.StatusOK)
	}

	var got struct {
		Items []VirtualKeyView `json:"items"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode virtual keys: %v", err)
	}
	if len(got.Items) != 1 || got.Items[0].ID != "vk-other" || got.Items[0].Key != "lk-other" {
		t.Fatalf("unexpected filtered virtual keys: %#v", got.Items)
	}
}

func TestLLMRouteGetReadsStaticRouteConfigManager(t *testing.T) {
	store := &testRouteStore{
		items: map[string]*routecore.RouteConfig{
			"chat-dynamic": mustRouteConfig(t, llmroutepkg.LLMRoute{
				RouteMetadata: llmroutepkg.RouteMetadata{Protocol: routecore.RouteProtocolOpenAI, ID: "chat-dynamic", MatchPolicy: routecore.RouteMatchPolicy{PathPrefix: "/dynamic"}},
				TargetPolicy: &llmroutepkg.RouteModelPolicy{
					DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "openai", UpstreamModel: "gpt-4.1"}},
				},
			}),
		},
	}
	handler := NewHandler(newTestAgentGateway(&testConfigStore{routeStore: store}, nil, nil, []llmroutepkg.LLMRoute{{
		RouteMetadata: llmroutepkg.RouteMetadata{Protocol: routecore.RouteProtocolOpenAI, ID: "chat-prod"},
		TargetPolicy: &llmroutepkg.RouteModelPolicy{
			DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "anthropic", UpstreamModel: "gpt-4.1"}},
		},
	}}, nil, disabledAdminProviders("openai", "anthropic")), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/llm/routes/chat-prod", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected get status: got %d want %d", rec.Code, http.StatusOK)
	}

	var got LLMRouteView
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode route: %v", err)
	}
	if got.ID != "chat-prod" {
		t.Fatalf("route id = %q, want chat-prod", got.ID)
	}
	if got.Source != "caddyfile" || !got.ReadOnly {
		t.Fatalf("unexpected route metadata: %#v", got)
	}
}

func TestLLMRouteListMarksStaticRoutesAsReadOnly(t *testing.T) {
	store := &testRouteStore{
		items: map[string]*routecore.RouteConfig{
			"chat-dynamic": mustRouteConfig(t, llmroutepkg.LLMRoute{
				RouteMetadata: llmroutepkg.RouteMetadata{Protocol: routecore.RouteProtocolOpenAI, ID: "chat-dynamic"},
				TargetPolicy: &llmroutepkg.RouteModelPolicy{
					DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "openai", UpstreamModel: "gpt-4.1"}},
				},
			}),
		},
	}
	handler := NewHandler(newTestAgentGateway(&testConfigStore{routeStore: store}, nil, nil, []llmroutepkg.LLMRoute{{
		RouteMetadata: llmroutepkg.RouteMetadata{Protocol: routecore.RouteProtocolOpenAI, ID: "chat-static", MatchPolicy: routecore.RouteMatchPolicy{PathPrefix: "/static"}},
		TargetPolicy: &llmroutepkg.RouteModelPolicy{
			DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "anthropic", UpstreamModel: "gpt-4.1"}},
		},
	}}, nil, disabledAdminProviders("openai", "anthropic")), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/llm/routes", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected list status: got %d want %d", rec.Code, http.StatusOK)
	}

	var got struct {
		Items []LLMRouteView `json:"items"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode routes: %v", err)
	}
	if len(got.Items) != 2 {
		t.Fatalf("item count = %d, want 2", len(got.Items))
	}

	byID := map[string]LLMRouteView{}
	for _, item := range got.Items {
		byID[item.ID] = item
	}
	if byID["chat-static"].Source != "caddyfile" || !byID["chat-static"].ReadOnly {
		t.Fatalf("unexpected static route metadata: %#v", byID["chat-static"])
	}
	if byID["chat-dynamic"].Source != "store" || byID["chat-dynamic"].ReadOnly {
		t.Fatalf("unexpected dynamic route metadata: %#v", byID["chat-dynamic"])
	}
}

func TestProviderModelViewIncludesResolvedAndSnapshotFields(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{
		modelStore: &testModelStore{
			items: map[string]*modelcatalog.ProviderModel{
				"openai-main\x00gpt-4.1-mini": {
					ProviderID:    "openai-main",
					UpstreamModel: "gpt-4.1-mini",
					Enabled:       true,
				},
			},
		},
	}, nil, nil, nil, nil, map[string]provider.Provider{
		"openai-main": &stubAdminProvider{
			cfg: provider.ProviderConfig{Id: "openai-main", ProviderType: "openai"},
			models: []provider.ModelInfo{{
				ID:          "gpt-4.1-mini",
				DisplayName: "GPT 4.1 Mini",
				Description: "fast chat",
				Capabilities: provider.ModelCapabilities{
					Streaming: true,
					Tools:     true,
				},
			}},
		},
	}), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	req := httptest.NewRequest(http.MethodGet, "/admin/llm/models/provider/openai-main/gpt-4.1-mini", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected get status: got %d want %d", rec.Code, http.StatusOK)
	}

	var got ProviderModelView
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode provider model view: %v", err)
	}
	if got.ProviderType != "openai" {
		t.Fatalf("ProviderType = %q, want openai", got.ProviderType)
	}
	if got.DisplayName != "GPT 4.1 Mini" {
		t.Fatalf("DisplayName = %q, want %q", got.DisplayName, "GPT 4.1 Mini")
	}
	if !got.Capabilities.Streaming || !got.Capabilities.Tools {
		t.Fatalf("Capabilities = %#v, want streaming+tools", got.Capabilities)
	}
	if got.SnapshotState != modelcatalog.SnapshotStatusOK {
		t.Fatalf("SnapshotState = %q, want %q", got.SnapshotState, modelcatalog.SnapshotStatusOK)
	}
}

func TestCreateProviderModelUsesStoreCreate(t *testing.T) {
	store := &testModelStore{}
	handler := NewHandler(newTestAgentGateway(&testConfigStore{providerStore: providerFixtures("openai-main"), modelStore: store}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	body := bytes.NewBufferString(`{"provider_id":"openai-main","upstream_model":"gpt-4.1","enabled":true}`)
	req := httptest.NewRequest(http.MethodPost, "/admin/llm/models/provider", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("unexpected create status: got %d want %d body=%s", rec.Code, http.StatusCreated, rec.Body.String())
	}
	if _, ok := store.items["openai-main\x00gpt-4.1"]; !ok {
		t.Fatalf("provider model was not created")
	}
}

func TestUpdateProviderModelUsesStoreUpdate(t *testing.T) {
	store := &testModelStore{
		items: map[string]*modelcatalog.ProviderModel{
			"openai-main\x00gpt-4.1": {
				ProviderID:    "openai-main",
				UpstreamModel: "gpt-4.1",
				Enabled:       false,
			},
		},
	}
	handler := NewHandler(newTestAgentGateway(&testConfigStore{providerStore: providerFixtures("openai-main"), modelStore: store}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	body := bytes.NewBufferString(`{"enabled":true}`)
	req := httptest.NewRequest(http.MethodPut, "/admin/llm/models/provider/openai-main/gpt-4.1", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected update status: got %d want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !store.items["openai-main\x00gpt-4.1"].Enabled {
		t.Fatalf("provider model was not updated")
	}
}

func TestUpdateProviderModelReturnsNotFoundWhenMissing(t *testing.T) {
	handler := NewHandler(newTestAgentGateway(&testConfigStore{providerStore: providerFixtures("openai-main"), modelStore: &testModelStore{}}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")

	body := bytes.NewBufferString(`{"enabled":true}`)
	req := httptest.NewRequest(http.MethodPut, "/admin/llm/models/provider/openai-main/gpt-4.1", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("unexpected update status: got %d want %d body=%s", rec.Code, http.StatusNotFound, rec.Body.String())
	}
}

func TestACPAdminAuditRecordsTraceID(t *testing.T) {
	sink := &adminCaptureSink{}
	observer := usage.NewObserver(sink)
	handler := &Handler{usageObserver: observer}

	req := httptest.NewRequest(http.MethodGet, "/admin/acp/runtime/inflight", nil)
	rec := httptest.NewRecorder()
	handler.handleListACPInFlight(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
	if len(sink.events) != 1 {
		t.Fatalf("events = %d, want 1", len(sink.events))
	}
	ev, ok := sink.events[0].(usage.ACPUsageEvent)
	if !ok {
		t.Fatalf("event type = %T, want ACPUsageEvent", sink.events[0])
	}
	if !usage.ValidTraceID(ev.TraceID) {
		t.Fatalf("trace_id = %q, want generated W3C trace id", ev.TraceID)
	}
	if !usage.ValidSpanID(ev.SpanID) {
		t.Fatalf("span_id = %q, want generated W3C span id", ev.SpanID)
	}
}

func TestACPAdminAuditUsesDirectAgentIdentityWithoutServiceID(t *testing.T) {
	sink := &adminCaptureSink{}
	handler := &Handler{usageObserver: usage.NewObserver(sink)}
	req := httptest.NewRequest(http.MethodDelete, "/admin/acp/runtime/agents/acp-agent/threads/thread-1", nil)
	req.SetPathValue("agent_id", "acp-agent")
	req.SetPathValue("thread_id", "thread-1")
	rec := httptest.NewRecorder()
	handler.handleCloseACPThread(rec, req)

	if rec.Code != http.StatusServiceUnavailable || len(sink.events) != 1 {
		t.Fatalf("status/events = %d/%#v", rec.Code, sink.events)
	}
	ev, ok := sink.events[0].(usage.ACPUsageEvent)
	if !ok || ev.RouteID != "/admin/acp" || ev.RouteKind != "acp" || ev.RouteProtocol != "admin" || ev.AgentID != "acp-agent" || ev.RuntimeType != agentpkg.RuntimeTypeACP || ev.Operation != "thread_close" || ev.ThreadID != "thread-1" || ev.ResultStatus != "error" {
		t.Fatalf("ACP Admin audit = %#v", sink.events[0])
	}
}

func loginForTest(t *testing.T, handler *Handler, username string, password string) string {
	t.Helper()
	_ = handler
	_ = username
	_ = password
	return "external-auth"
}

func TestDeleteSharedLLMRouteChecksAllAgentReferences(t *testing.T) {
	ctx := t.Context()
	store := &testRouteStore{items: map[string]*routecore.RouteConfig{
		"shared": {ID: "shared", Kind: routecore.RouteKindLLM, Protocol: "openai"},
	}}
	routes := routecore.NewRouteConfigManager(store)
	agents := agentpkg.NewManager(newAgentConfigStore())
	for _, id := range []string{"a", "b"} {
		if err := agents.Create(ctx, agentpkg.Agent{
			ID: id, Name: id,
			Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{CardURL: "https://example.com/card", Protocol: "a2a"}},
			Routes:  agentpkg.Routes{LLMRouteIDs: []string{"shared"}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	h := &Handler{agentManager: agents, routeConfigManager: routes}
	remove := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "/admin/llm/routes/shared", nil)
		req.SetPathValue("id", "shared")
		rec := httptest.NewRecorder()
		h.handleDeleteLLMRoute(rec, req)
		return rec
	}
	rec := remove()
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "a, b") {
		t.Fatalf("shared delete = %d %s", rec.Code, rec.Body.String())
	}
	if err := agents.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if rec := remove(); rec.Code != http.StatusConflict {
		t.Fatalf("remaining reference not protected: %d", rec.Code)
	}
	if err := agents.Delete(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if rec := remove(); rec.Code != http.StatusOK {
		t.Fatalf("unreferenced delete = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAgentResourceRouteValidationAndDeletedReferences(t *testing.T) {
	store := &testRouteStore{items: map[string]*routecore.RouteConfig{
		"chat":  storedChatRouteFixture(),
		"tools": {ID: "tools", Kind: routecore.RouteKindMCP, Protocol: "mcp", MatchPolicy: routecore.RouteMatchPolicy{PathPrefix: "/tools"}},
	}}
	gw := newTestAgentGateway(&testConfigStore{routeStore: store, agentStore: newAgentConfigStore()}, nil, nil, nil, nil, disabledAdminProviders("openai"))
	h := NewHandler(gw, nil)
	a := agentpkg.Agent{
		ID: "a", Name: "a", Disabled: true,
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{CardURL: "https://example.com/card", Protocol: "a2a"}},
	}
	write := func(update bool, routes agentpkg.Routes) *httptest.ResponseRecorder {
		t.Helper()
		a.Routes = routes
		body, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/admin/agents", bytes.NewReader(body))
		req.SetPathValue("id", a.ID)
		rec := httptest.NewRecorder()
		if update {
			h.handleUpdateAgent(rec, req)
		} else {
			h.handleCreateAgent(rec, req)
		}
		return rec
	}
	invalid := []agentpkg.Routes{
		{LLMRouteIDs: []string{"missing"}},
		{LLMRouteIDs: []string{"tools"}},
		{MCPRouteIDs: []string{"chat"}},
		{MCPRouteIDs: []string{"missing"}},
	}
	for _, routes := range invalid {
		if rec := write(false, routes); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid create %+v = %d %s", routes, rec.Code, rec.Body.String())
		}
	}
	if rec := write(false, agentpkg.Routes{LLMRouteIDs: []string{"chat"}, MCPRouteIDs: []string{"tools"}}); rec.Code != http.StatusCreated {
		t.Fatalf("valid create = %d %s", rec.Code, rec.Body.String())
	}
	for _, routes := range invalid {
		if rec := write(true, routes); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid update %+v = %d %s", routes, rec.Code, rec.Body.String())
		}
	}
	remove := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "/admin/llm/routes/chat", nil)
		req.SetPathValue("id", "chat")
		rec := httptest.NewRecorder()
		h.handleDeleteLLMRoute(rec, req)
		return rec
	}
	if rec := remove(); rec.Code != http.StatusConflict {
		t.Fatalf("delete referenced route = %d %s", rec.Code, rec.Body.String())
	}
	if rec := write(true, agentpkg.Routes{}); rec.Code != http.StatusOK {
		t.Fatalf("clear references = %d %s", rec.Code, rec.Body.String())
	}
	if rec := remove(); rec.Code != http.StatusOK {
		t.Fatalf("delete unreferenced route = %d %s", rec.Code, rec.Body.String())
	}
	for _, update := range []bool{false, true} {
		if rec := write(update, agentpkg.Routes{LLMRouteIDs: []string{"chat"}}); rec.Code != http.StatusBadRequest {
			t.Fatalf("write deleted route reference (update=%v) = %d %s", update, rec.Code, rec.Body.String())
		}
	}
}

func TestDeleteMCPRouteProtectsAgentReferences(t *testing.T) {
	store := &testRouteStore{items: map[string]*routecore.RouteConfig{
		"tools": {ID: "tools", Kind: routecore.RouteKindMCP, Protocol: "mcp"},
	}}
	gw := newTestAgentGateway(&testConfigStore{routeStore: store, agentStore: newAgentConfigStore()}, nil, nil, nil, nil)
	h := NewHandler(gw, nil)
	a := agentpkg.Agent{
		ID: "a", Name: "a", Disabled: true,
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{CardURL: "https://example.com/card", Protocol: "a2a"}},
		Routes:  agentpkg.Routes{MCPRouteIDs: []string{"tools"}},
	}
	if err := gw.AgentManager().Create(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	remove := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "/admin/mcp/routes/tools", nil)
		req.SetPathValue("id", "tools")
		rec := httptest.NewRecorder()
		h.handleDeleteMCPRoute(rec, req)
		return rec
	}
	if rec := remove(); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "agents: a") {
		t.Fatalf("referenced MCP route delete = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := gw.MCPRouteResolver().GetConfig(t.Context(), "tools"); err != nil {
		t.Fatalf("referenced route was deleted: %v", err)
	}
	// A rejected deletion must leave the dependency valid for subsequent updates.
	a.Name = "renamed"
	if err := gw.AgentManager().Update(t.Context(), a.ID, a); err != nil {
		t.Fatalf("update after rejected deletion: %v", err)
	}
	a.Routes.MCPRouteIDs = nil
	if err := gw.AgentManager().Update(t.Context(), a.ID, a); err != nil {
		t.Fatal(err)
	}
	if rec := remove(); rec.Code != http.StatusOK {
		t.Fatalf("unreferenced MCP route delete = %d %s", rec.Code, rec.Body.String())
	}
	if rec := remove(); rec.Code != http.StatusNotFound {
		t.Fatalf("missing MCP route delete = %d %s", rec.Code, rec.Body.String())
	}
	a.Routes.MCPRouteIDs = []string{"tools"}
	body, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, "/admin/agents/a", bytes.NewReader(body))
	req.SetPathValue("id", "a")
	rec := httptest.NewRecorder()
	h.handleUpdateAgent(rec, req)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "agent not found") {
		t.Fatalf("deleted MCP reference update = %d %s", rec.Code, rec.Body.String())
	}
}

func providerFixtures(ids ...string) configstore.ConfigStore {
	items := map[string]*provider.ProviderConfig{}
	for _, id := range ids {
		items[id] = &provider.ProviderConfig{Id: id, ProviderType: "openai"}
	}
	return &testProviderConfigStore{items: items}
}

func TestLLMRouteWritesRejectUnknownFields(t *testing.T) {
	store := &testRouteStore{items: map[string]*routecore.RouteConfig{}}
	handler := NewHandler(newTestAgentGateway(&testConfigStore{routeStore: store}, nil, nil, nil, nil), nil)
	token := loginForTest(t, handler, "admin", "secret-pass")
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		for _, field := range []string{`"match":{"path_prefix":"/typo"}`, `"match_policy":{"path_prefx":"/typo"}`, `"auth_policy":{"require_virtual_kee":true}`} {
			t.Run(method+field, func(t *testing.T) {
				path := "/admin/llm/routes"
				if method == http.MethodPut {
					path += "/typo"
				}
				body := `{"id":"typo","protocol":"openai",` + field + `,"target_policy":{"type":"models","model_targets":[{"kind":"provider-model","provider_id":"p","upstream_model":"m"}]}}`
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown field") {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				if len(store.items) != 0 {
					t.Fatal("invalid route was persisted")
				}
			})
		}
	}
}
