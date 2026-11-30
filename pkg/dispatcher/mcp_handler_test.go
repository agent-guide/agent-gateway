package dispatcher

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agent-guide/agent-gateway/pkg/configstore"
	configstoreschema "github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	"github.com/agent-guide/agent-gateway/pkg/gateway"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	virtualkeypkg "github.com/agent-guide/agent-gateway/pkg/gateway/virtualkey"
)

type testConfigStoreBackend struct {
	store configstore.ConfigStore
}

func (b *testConfigStoreBackend) Register(string, configstore.StoreSchema) error {
	return nil
}

func (b *testConfigStoreBackend) Get(name string) (configstore.ConfigStore, error) {
	switch name {
	case configstoreschema.StoreProviders,
		configstoreschema.StoreCredentials,
		configstoreschema.StoreRoutes,
		configstoreschema.StoreVirtualKeys,
		configstoreschema.StoreProviderModels,
		configstoreschema.StoreLogicalModels,
		configstoreschema.StoreConnectors,
		configstoreschema.StoreAgents:
		return b.store, nil
	default:
		return nil, configstore.ErrUnknownStoreName
	}
}

type emptyConfigStore struct{}

func (emptyConfigStore) List(context.Context) ([]any, error)                    { return nil, nil }
func (emptyConfigStore) ListByTag(context.Context, string) ([]any, error)       { return nil, nil }
func (emptyConfigStore) ListByTagPrefix(context.Context, string) ([]any, error) { return nil, nil }
func (emptyConfigStore) Create(context.Context, any) error                      { return nil }
func (emptyConfigStore) Update(context.Context, any) error                      { return nil }
func (emptyConfigStore) Delete(context.Context, ...any) error                   { return nil }
func (emptyConfigStore) Get(context.Context, ...any) (any, error) {
	return nil, configstore.ErrNotFound
}
func (emptyConfigStore) GetByIndex(context.Context, string, any) (any, error) {
	return nil, configstore.ErrNotFound
}

type singleVirtualKeyStore struct {
	emptyConfigStore
	keyID      string
	key        string
	route      string
	rateLimits *virtualkeypkg.VirtualKeyRateLimits
}

func (s singleVirtualKeyStore) GetByIndex(_ context.Context, _ string, value any) (any, error) {
	key, _ := value.(string)
	if key != s.key {
		return nil, configstore.ErrNotFound
	}
	return &virtualkeypkg.VirtualKey{
		ID:              s.keyID,
		Key:             s.key,
		AllowedRouteIDs: []string{s.route},
		RateLimits:      s.rateLimits,
	}, nil
}

func TestDispatchMCPUsesGatewayVirtualKeyResolution(t *testing.T) {
	t.Parallel()

	const routeID = "mcp-route"
	gw := gateway.NewAgentGateway()
	if err := gw.Bootstrap(t.Context(), gateway.BootstrapOptions{
		StaticMCPRoutes: []routecore.RouteConfig{{
			ID: routeID, Kind: routecore.RouteKindMCP, Protocol: routecore.RouteProtocolMCP,
			MatchPolicy:  routecore.RouteMatchPolicy{PathPrefix: "/mcp"},
			AuthPolicy:   routecore.RouteAuthPolicy{RequireVirtualKey: true},
			TargetPolicy: json.RawMessage(`{"kind":"connector","connector_id":"svc-1"}`),
		}},
		ConfigStoreBackend: &testConfigStoreBackend{store: singleVirtualKeyStore{
			keyID: "vk-1",
			key:   "secret-key",
			route: routeID,
		}},
	}); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	t.Cleanup(gw.Close)

	handler := NewHandler(gw, nil, nil, HandlerOptions{EnableMCP: true})
	for _, tc := range []struct {
		name   string
		bearer string
		status int
	}{
		{"missing key", "", http.StatusUnauthorized},
		{"valid key", "Bearer secret-key", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"ping"}`))
			if tc.bearer != "" {
				req.Header.Set("Authorization", tc.bearer)
			}
			rec := httptest.NewRecorder()
			if err := handler.Dispatch(rec, req, nil); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == http.StatusOK && !strings.Contains(rec.Body.String(), `"result":{}`) {
				t.Fatalf("unexpected body: %s", rec.Body.String())
			}
		})
	}
}
