package sqlite

import (
	"context"
	"strings"
	"testing"

	configstore "github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	"gorm.io/gorm"
)

func TestRegisterDefaultStoresRegistersAllSchemas(t *testing.T) {
	t.Helper()

	creator, err := Open(context.Background(), Config{
		SQLitePath: t.TempDir() + "/configstore.db",
	}, nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	backend := configstore.NewBackend(creator)
	if err := schema.RegisterDefaultStores(backend); err != nil {
		t.Fatalf("register default stores: %v", err)
	}

	for _, name := range []string{
		schema.StoreProviders,
		schema.StoreCredentials,
		schema.StoreRoutes,
		schema.StoreVirtualKeys,
		schema.StoreProviderModels,
		schema.StoreACPLaunchers,
	} {
		if _, err := backend.Get(name); err != nil {
			t.Fatalf("build registered store %q: %v", name, err)
		}
	}
}

func TestRegisterDefaultStoresMigratesStoredAgentRouteProtocol(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/configstore.db"
	creator, err := Open(ctx, Config{SQLitePath: path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := creator.NewStore(schema.RouteSchema); err != nil {
		t.Fatal(err)
	}
	const legacy = `{"id":"old","kind":"agent","protocol":"agent","target_policy":{"kind":"agent","agent_id":"codex"},"unknown":"preserved"}`
	const want = `{"id":"old","kind":"agent","protocol":"at","target_policy":{"kind":"agent","agent_id":"codex"},"unknown":"preserved"}`
	const padded = `{"id":"padded","Kind":"agent","Protocol":"\u00a0agent\t","target_policy":{"agent_id":"codex"}}`
	const wantPadded = `{"id":"padded","Kind":"agent","Protocol":"at","target_policy":{"agent_id":"codex"}}`
	const caseVariants = `{ "id": "case-variants", "kind": "llm", "Kind": "agent", "PROTOCOL": "a2a", "Protocol":  "agent", "protocol": null, "target_policy": {"agent_id": "codex"} }`
	const wantCaseVariants = `{ "id": "case-variants", "kind": "llm", "Kind": "agent", "PROTOCOL": "a2a", "Protocol":  "at", "protocol": null, "target_policy": {"agent_id": "codex"} }`
	const native = `{ "id":"native", "kind":"agent", "protocol":"a2a" }`
	const other = `{ "id":"other", "kind":"llm", "protocol":"agent" }`
	const damaged = `{`
	const duplicate = `{"id":"duplicate","kind":"agent","protocol":"agent","protocol":"agent"}`
	for id, config := range map[string]string{"old": legacy, "padded": padded, "case-variants": caseVariants, "native": native, "other": other, "damaged": damaged, "duplicate": duplicate} {
		if err := creator.Database().Exec(`INSERT INTO routes (id,tag,config,updated_at) VALUES (?,?,?,'2025-12-01 00:00:00')`, id, "kept", config).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := creator.Close(); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		creator, err := Open(ctx, Config{SQLitePath: path}, nil)
		if err != nil {
			t.Fatal(err)
		}
		backend := configstore.NewBackend(creator)
		t.Cleanup(func() { _ = backend.Close() })
		if err := schema.RegisterDefaultStores(backend); err != nil {
			t.Fatal(err)
		}
		store, err := backend.Get(schema.StoreRoutes)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"old", "padded", "case-variants"} {
			item, err := store.Get(ctx, id)
			if err != nil {
				t.Fatalf("read migrated route %q: %v, %v", id, item, err)
			}
			route := *item.(*routecore.RouteConfig)
			if route.Kind != routecore.RouteKindAgent || route.Protocol != routecore.RouteProtocolAT {
				t.Fatalf("migrated route %q kind/protocol = %q/%q", id, route.Kind, route.Protocol)
			}
			route.Protocol = "agent"
			if err := store.Update(ctx, &route); err == nil || !strings.Contains(err.Error(), "protocol must be") {
				t.Fatalf("update %q with removed protocol: %v", id, err)
			}
			route.ID += "-new"
			if err := store.Create(ctx, &route); err == nil || !strings.Contains(err.Error(), "protocol must be") {
				t.Fatalf("create %q with removed protocol: %v", route.ID, err)
			}
		}
		for id, expected := range map[string]string{"old": want, "padded": wantPadded, "case-variants": wantCaseVariants, "native": native, "other": other, "damaged": damaged, "duplicate": duplicate} {
			var config, tag, updatedAt string
			row := creator.Database().Raw(`SELECT config,tag,CAST(updated_at AS TEXT) FROM routes WHERE id=?`, id).Row()
			if err := row.Scan(&config, &tag, &updatedAt); err != nil || config != expected || tag != "kept" || updatedAt != "2025-12-01 00:00:00" {
				t.Fatalf("route %q: config=%s tag=%q updated_at=%q err=%v", id, config, tag, updatedAt, err)
			}
		}
		if err := backend.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgentRouteProtocolMigrationRollsBackOnReadbackMismatch(t *testing.T) {
	creator, err := Open(t.Context(), Config{SQLitePath: t.TempDir() + "/configstore.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = creator.Close() })
	if _, err := creator.NewStore(schema.RouteSchema); err != nil {
		t.Fatal(err)
	}
	db := creator.Database()
	for _, statement := range []string{
		`INSERT INTO routes (id, config) VALUES
			('first', '{"id":"first","kind":"agent","protocol":"agent"}'),
			('second', '{"id":"second","kind":"agent","protocol":"agent"}')`,
		`CREATE TRIGGER restore_agent_protocol AFTER UPDATE OF config ON routes
			WHEN NEW.id = 'second'
			BEGIN UPDATE routes SET config = OLD.config WHERE id = NEW.id; END`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := creator.NewStore(schema.RouteSchema); err == nil || !strings.Contains(err.Error(), `route "second" did not retain its migrated configuration`) {
		t.Fatalf("migration error = %v", err)
	}
	var legacy int
	if err := db.Raw(`SELECT COUNT(*) FROM routes WHERE json_extract(config, '$.protocol') = 'agent'`).Row().Scan(&legacy); err != nil || legacy != 2 {
		t.Fatalf("legacy route count after rollback = %d, err = %v", legacy, err)
	}
}

// TestBackendForwardsDatabase guards generic connection borrowing without
// giving the configuration backend responsibility for another domain schema.
func TestBackendForwardsDatabase(t *testing.T) {
	creator, err := Open(context.Background(), Config{
		SQLitePath: t.TempDir() + "/configstore.db",
	}, nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	var backend configstore.ConfigStoreBackend = configstore.NewBackend(creator)
	provider, ok := backend.(interface{ Database() *gorm.DB })
	if !ok {
		t.Fatalf("generic backend does not expose its database")
	}
	if provider.Database() == nil {
		t.Fatalf("forwarded Database returned nil")
	}
}

func TestOpenEnablesWALJournalMode(t *testing.T) {
	creator, err := Open(t.Context(), Config{SQLitePath: t.TempDir() + "/configstore.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	var mode string
	if err := creator.db.Raw("PRAGMA journal_mode").Scan(&mode).Error; err != nil {
		t.Fatalf("query journal mode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
}
