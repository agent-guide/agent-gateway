package gateway

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	"github.com/agent-guide/agent-gateway/pkg/gateway/virtualkey"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

func createGrantRoutes(t *testing.T, g *AgentGateway, ids ...string) {
	t.Helper()
	if err := g.ProviderManager().CreateConfig(t.Context(), provider.ProviderConfig{Id: "p", ProviderType: "openai"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := g.RouteConfigManager().Create(t.Context(), providerRoute(id, "p"), ""); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDeleteRouteRevokesOnlyMatchingGrants(t *testing.T) {
	g, backend, _ := controlPlaneGateway(t)
	ctx := t.Context()
	createGrantRoutes(t, g, "chat", "keep")
	keys := g.VirtualKeyManager()
	before := []virtualkey.VirtualKey{
		{ID: "one", Key: "k1", AllowedRouteIDs: []string{"chat", "chat"}},
		{ID: "many", Key: "k2", AllowedRouteIDs: []string{"chat", "keep", "chat"}, Tag: "app", Description: "example", StatusMessage: "ok", ExpiresAt: time.Now().UTC().Add(time.Hour),
			RateLimits: &virtualkey.VirtualKeyRateLimits{LLM: &virtualkey.RateLimit{RequestsPerMinute: 1, Burst: 1}}},
		{ID: "disabled", Key: "k3", Disabled: true, AllowedRouteIDs: []string{"chat", "keep"}},
		{ID: "expired", Key: "k4", ExpiresAt: time.Unix(1, 0).UTC(), AllowedRouteIDs: []string{"chat"}},
		{ID: "global", Key: "k5"},
		{ID: "other", Key: "k6", AllowedRouteIDs: []string{"keep"}},
	}
	for _, key := range before {
		if err := keys.Create(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	// Compare the immediately published values, before any List or restart
	// can replace timestamps with the authoritative SQLite values.
	if err := keys.SetDisabled(ctx, "other", true); err != nil {
		t.Fatal(err)
	}
	for i, key := range before {
		got, err := keys.GetByKey(ctx, key.Key)
		if err != nil {
			t.Fatal(err)
		}
		before[i] = got
	}
	if a, err := keys.Admit(ctx, before[1], virtualkey.RateLimitDimensionLLM); err != nil || !a.Allowed {
		t.Fatalf("first admission: %+v %v", a, err)
	}
	store, _ := backend.Get(schema.StoreVirtualKeys)
	cold := &virtualkey.VirtualKey{ID: "cold", Key: "uncached", AllowedRouteIDs: []string{"chat"}}
	if err := store.Create(ctx, cold); err != nil {
		t.Fatal(err)
	}
	rawCold, err := store.Get(ctx, cold.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.LLMRouteResolver().DeleteConfig(ctx, "chat"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.RouteConfigManager().Get(ctx, "chat"); !errors.Is(err, routecore.ErrRouteNotConfigured) {
		t.Fatalf("deleted route still published: %v", err)
	}
	if err := g.RouteConfigManager().Create(ctx, providerRoute("chat", "p"), ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range append(before, *rawCold.(*virtualkey.VirtualKey)) {
		expected := key
		switch key.ID {
		case "one", "expired", "cold":
			expected.Disabled, expected.RouteGrantRequired = true, true
			expected.AllowedRouteIDs = nil
		case "many", "disabled":
			expected.AllowedRouteIDs = []string{"keep"}
		}
		got, err := keys.GetByKey(ctx, key.Key)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := store.Get(ctx, key.ID)
		if err != nil {
			t.Fatal(err)
		}
		persisted := *raw.(*virtualkey.VirtualKey)
		if slices.Contains(key.AllowedRouteIDs, "chat") {
			expected.UpdatedAt = got.UpdatedAt
		}
		if !reflect.DeepEqual(got, expected) || !reflect.DeepEqual(persisted, expected) {
			t.Errorf("key %s: grants, identity or metadata changed unexpectedly", key.ID)
		}
		if (got.ValidateForRoute("chat") == nil) != (key.ID == "global") {
			t.Errorf("unexpected access to reused route for %s", key.ID)
		}
	}
	if a, err := keys.Admit(ctx, before[1], virtualkey.RateLimitDimensionLLM); err != nil || a.Allowed {
		t.Fatalf("revocation reset quota: %+v %v", a, err)
	}
	keys.Reset()
	revoked, err := keys.GetByKey(ctx, "k1")
	if err != nil || !revoked.Disabled || !revoked.RouteGrantRequired || len(revoked.AllowedRouteIDs) != 0 {
		t.Fatalf("revocation did not survive a cold load: %v", err)
	}
	if err := keys.Update(ctx, "one", virtualkey.VirtualKey{Disabled: true, Description: "edit"}); err != nil {
		t.Fatal(err)
	}
	if err := keys.Update(ctx, "one", virtualkey.VirtualKey{}); !errors.Is(err, virtualkey.ErrRouteGrantRequired) {
		t.Fatalf("unrestricted replacement: %v", err)
	}
	revoked.Disabled = false
	revoked.AllowedRouteIDs = []string{"keep"}
	if err := keys.Update(ctx, "one", revoked); err != nil {
		t.Fatal(err)
	}
	if key, err := keys.GetByKey(ctx, "k1"); err != nil || key.ValidateForRoute("keep") != nil || key.ValidateForRoute("chat") == nil {
		t.Fatalf("unexpected access after regrant: %v", err)
	}
}

func TestDeleteMCPAndAgentRoutesRevokesGrants(t *testing.T) {
	g, _, _ := controlPlaneGateway(t)
	ctx := t.Context()
	if err := g.ConnectorManager().Create(ctx, referenceConnector("tools")); err != nil {
		t.Fatal(err)
	}
	if err := g.AgentManager().Create(ctx, referencingAgent("worker", "tools")); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []routecore.RouteConfig{
		{ID: "tools", Kind: routecore.RouteKindMCP, Protocol: routecore.RouteProtocolMCP, Disabled: true, MatchPolicy: routecore.RouteMatchPolicy{PathPrefix: "/mcp"}, TargetPolicy: []byte(`{"kind":"connector","connector_id":"tools"}`)},
		{ID: "worker", Kind: routecore.RouteKindAgent, Protocol: routecore.RouteProtocolAT, MatchPolicy: routecore.RouteMatchPolicy{PathPrefix: "/worker"}, TargetPolicy: []byte(`{"agent_id":"worker"}`)},
	} {
		if err := g.RouteConfigManager().Create(ctx, cfg, ""); err != nil {
			t.Fatal(err)
		}
	}
	keys := g.VirtualKeyManager()
	if err := keys.Create(ctx, virtualkey.VirtualKey{ID: "vk", Key: "k", AllowedRouteIDs: []string{"tools", "worker"}}); err != nil {
		t.Fatal(err)
	}
	if err := g.AgentRouteResolver().DeleteConfig(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	if key, err := keys.GetByID(ctx, "vk"); err != nil || key.Disabled || !slices.Equal(key.AllowedRouteIDs, []string{"tools"}) {
		t.Fatalf("disabled route lost its grant: %v", err)
	}
	if err := g.MCPRouteResolver().DeleteConfig(ctx, "tools"); err != nil {
		t.Fatal(err)
	}
	if key, err := keys.GetByID(ctx, "vk"); err != nil || !key.Disabled || !key.RouteGrantRequired || len(key.AllowedRouteIDs) != 0 {
		t.Fatalf("last grant not revoked: %v", err)
	}
}

func TestVirtualKeyWriteRollsBackChangedGrants(t *testing.T) {
	g, _, creator := controlPlaneGateway(t)
	ctx := t.Context()
	createGrantRoutes(t, g, "chat")
	keys := g.VirtualKeyManager()
	key := virtualkey.VirtualKey{ID: "one", Key: "secret", AllowedRouteIDs: []string{"chat"}}
	if err := keys.Create(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := creator.Database().Exec(`CREATE TRIGGER lose_grants AFTER UPDATE ON virtual_keys BEGIN
		UPDATE virtual_keys SET config=json_remove(config,'$.allowed_route_ids') WHERE id=NEW.id;
	END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := keys.SetDisabled(ctx, key.ID, true); err == nil {
		t.Fatal("accepted an update that dropped the stored grant")
	}
	keys.Reset()
	got, err := keys.GetByKey(ctx, key.Key)
	if err != nil || got.Disabled || !slices.Equal(got.AllowedRouteIDs, key.AllowedRouteIDs) {
		t.Fatalf("failed update was persisted: %v", err)
	}
}

func TestRouteRevocationTransactionOutcomes(t *testing.T) {
	for _, mode := range []string{"write failure", "ignored revocation", "delete clears grants", "late grant change", "lost expiry", "unsupported", "rollback", "lost acknowledgement"} {
		t.Run(mode, func(t *testing.T) {
			g, backend, creator := controlPlaneGateway(t)
			ctx := t.Context()
			createGrantRoutes(t, g, "r")
			keys := g.VirtualKeyManager()
			if err := keys.Create(ctx, virtualkey.VirtualKey{ID: "vk", Key: "k", AllowedRouteIDs: []string{"r"}, ExpiresAt: time.Now().UTC().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "write failure":
				if err := creator.Database().Exec(`CREATE TRIGGER fail_revoke BEFORE UPDATE ON virtual_keys BEGIN SELECT RAISE(ABORT,'injected failure'); END`).Error; err != nil {
					t.Fatal(err)
				}
			case "ignored revocation":
				if err := creator.Database().Exec(`CREATE TRIGGER ignore_revoke AFTER UPDATE ON virtual_keys BEGIN UPDATE virtual_keys SET config=OLD.config WHERE id=NEW.id; END`).Error; err != nil {
					t.Fatal(err)
				}
			case "delete clears grants":
				if err := creator.Database().Exec(`CREATE TRIGGER clear_grants AFTER DELETE ON routes BEGIN
					UPDATE virtual_keys SET config=json_remove(config,'$.allowed_route_ids','$.route_grant_required','$.disabled') WHERE id='vk';
				END`).Error; err != nil {
					t.Fatal(err)
				}
			case "late grant change":
				if err := keys.Create(ctx, virtualkey.VirtualKey{ID: "vk2", Key: "k2", AllowedRouteIDs: []string{"r"}}); err != nil {
					t.Fatal(err)
				}
				// The second write changes the first key after its individual readback.
				if err := creator.Database().Exec(`CREATE TRIGGER late_change AFTER UPDATE ON virtual_keys WHEN NEW.id='vk2' BEGIN
					UPDATE virtual_keys SET config=json_set(config,'$.allowed_route_ids',json('["r"]'),
						'$.disabled',json('false'),'$.route_grant_required',json('false')) WHERE id='vk';
				END`).Error; err != nil {
					t.Fatal(err)
				}
			case "lost expiry":
				if err := creator.Database().Exec(`CREATE TRIGGER lose_expiry AFTER UPDATE ON virtual_keys BEGIN
					UPDATE virtual_keys SET config=json_remove(config,'$.expires_at') WHERE id=NEW.id;
				END`).Error; err != nil {
					t.Fatal(err)
				}
			case "unsupported":
				g.control.backend = struct{ configstore.ConfigStoreBackend }{backend}
			case "rollback", "lost acknowledgement":
				g.control.backend = &uncertainProviderTransaction{ConfigStoreBackend: backend, rollback: mode == "rollback", uncertain: true}
			}
			committed := mode == "lost acknowledgement"
			err := g.RouteConfigManager().Delete(ctx, "r")
			if (err == nil) != committed || (mode == "unsupported" && !errors.Is(err, configstore.ErrTransactionsUnsupported)) {
				t.Fatalf("unexpected outcome: %v", err)
			}
			routes, _ := backend.Get(schema.StoreRoutes)
			_, storedErr := routes.Get(ctx, "r")
			_, publishedErr := g.RouteConfigManager().Get(ctx, "r")
			key, keyErr := keys.GetByKey(ctx, "k")
			if keyErr == nil && (key.ValidateForRoute("unrelated") == nil || key.RouteGrantRequired != committed) {
				t.Fatal("route deletion widened key access or lost the grant requirement")
			}
			if (storedErr != nil) != committed || (publishedErr != nil) != committed || keyErr != nil || (key.ValidateForRoute("r") != nil) != committed {
				t.Fatalf("inconsistent route/key state: %v %v %v", storedErr, publishedErr, keyErr)
			}
		})
	}
}

func TestConcurrentRouteDeletionAndGrantWrites(t *testing.T) {
	g, _, _ := controlPlaneGateway(t)
	ctx := t.Context()
	createGrantRoutes(t, g, "keep")
	keys := g.VirtualKeyManager()
	for i := range 12 {
		id := fmt.Sprintf("r%d", i)
		if err := g.RouteConfigManager().Create(ctx, providerRoute(id, "p"), ""); err != nil {
			t.Fatal(err)
		}
		key := virtualkey.VirtualKey{ID: id, Key: "k" + id, AllowedRouteIDs: []string{"keep"}}
		if err := keys.Create(ctx, key); err != nil {
			t.Fatal(err)
		}
		key.AllowedRouteIDs = append(key.AllowedRouteIDs, id)
		var updateErr, deleteErr error
		var wg sync.WaitGroup
		wg.Go(func() { updateErr = keys.Update(ctx, id, key) })
		wg.Go(func() { deleteErr = g.RouteConfigManager().Delete(ctx, id) })
		wg.Wait()
		if deleteErr != nil || (updateErr != nil && !errors.Is(updateErr, ErrDependencyNotConfigured)) {
			t.Fatalf("update=%v delete=%v", updateErr, deleteErr)
		}
		if got, err := keys.GetByKey(ctx, key.Key); err != nil || !slices.Equal(got.AllowedRouteIDs, []string{"keep"}) {
			t.Fatalf("stale grant survived: %v", err)
		}
		if err := keys.Update(ctx, id, key); !errors.Is(err, ErrDependencyNotConfigured) {
			t.Fatalf("stale update accepted: %v", err)
		}
	}
}

func TestLegacyGrantCanBeDisabledButNotReenabled(t *testing.T) {
	g, backend, _ := controlPlaneGateway(t)
	ctx := t.Context()
	store, _ := backend.Get(schema.StoreVirtualKeys)
	key := virtualkey.VirtualKey{ID: "legacy", Key: "k", AllowedRouteIDs: []string{"gone"}}
	if err := store.Create(ctx, &key); err != nil {
		t.Fatal(err)
	}
	key.Disabled = true
	if err := g.VirtualKeyManager().Update(ctx, key.ID, key); err != nil {
		t.Fatal(err)
	}
	key.Disabled = false
	if err := g.VirtualKeyManager().Update(ctx, key.ID, key); !errors.Is(err, ErrDependencyNotConfigured) {
		t.Fatalf("legacy key reenabled without repairing grants: %v", err)
	}
	if err := g.VirtualKeyManager().SetDisabled(ctx, key.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := g.VirtualKeyManager().SetDisabled(ctx, key.ID, false); !errors.Is(err, ErrDependencyNotConfigured) {
		t.Fatalf("enable accepted missing grants: %v", err)
	}
}

type unavailableRouteReadback struct{ *uncertainProviderTransaction }

func (b unavailableRouteReadback) Get(name string) (configstore.ConfigStore, error) {
	if name == schema.StoreRoutes {
		return nil, errors.New("route readback unavailable")
	}
	return b.ConfigStoreBackend.Get(name)
}

func TestUnconfirmedRouteDeletionWithdrawsAccessUntilRefresh(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", rollback), func(t *testing.T) {
			g, backend, _ := controlPlaneGateway(t)
			ctx := t.Context()
			createGrantRoutes(t, g, "r")
			keys := g.VirtualKeyManager()
			if err := keys.Create(ctx, virtualkey.VirtualKey{ID: "vk", Key: "k", AllowedRouteIDs: []string{"r"}}); err != nil {
				t.Fatal(err)
			}
			g.control.backend = unavailableRouteReadback{&uncertainProviderTransaction{
				ConfigStoreBackend: backend, rollback: rollback, uncertain: true,
			}}
			routes := g.RouteConfigManager()
			if err := routes.Delete(ctx, "r"); !errors.Is(err, routecore.ErrRouteDeletionUnconfirmed) {
				t.Fatalf("unconfirmed result: %v", err)
			}
			if routes.HasPublishedRoute("r") {
				t.Fatal("unconfirmed route still available")
			}
			g.control.backend = backend
			if err := routes.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			key, err := keys.GetByKey(ctx, "k")
			if err != nil || routes.HasPublishedRoute("r") != rollback || (key.ValidateForRoute("r") == nil) != rollback {
				t.Fatalf("unconfirmed deletion did not reconcile: %v", err)
			}
		})
	}
}
