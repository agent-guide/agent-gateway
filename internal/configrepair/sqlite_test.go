package configrepair

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-guide/agent-gateway/pkg/agent"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	configsqlite "github.com/agent-guide/agent-gateway/pkg/configstore/sqlite"
	"github.com/agent-guide/agent-gateway/pkg/gateway"
	"github.com/agent-guide/agent-gateway/pkg/gateway/modelcatalog"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	"github.com/agent-guide/agent-gateway/pkg/gateway/virtualkey"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/openai"
	"go.uber.org/zap"
)

func oldDatabase(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA wal_autocheckpoint=0`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"providers", "routes", "agents"} {
		if _, err := db.Exec(`CREATE TABLE ` + table + ` (id TEXT PRIMARY KEY,tag TEXT,config TEXT,created_at DATETIME,updated_at DATETIME)`); err != nil {
			t.Fatal(err)
		}
	}
	rows := []Record{
		{Family: "providers", ID: "p", Data: json.RawMessage(`{"id":"p","provider_type":"openai"}`)},
		{Family: "routes", ID: "a", Data: json.RawMessage(`{"id":"a","kind":"llm","protocol":"openai","match_policy":{"path_prefix":"/api"},"target_policy":{"provider_id":"p"}}`)},
		{Family: "routes", ID: "b", Data: json.RawMessage(`{"id":"b","kind":"llm","protocol":"openai","disabled":true,"match_policy":{"path_prefix":"/api"},"target_policy":{"provider_id":"p","provider_target":{"provider_id":"q"}}}`)},
		{Family: "agents", ID: "agent", Data: json.RawMessage(`{"id":"agent","name":"Agent","disabled":true,"runtime":{"type":"http","http":{"card_url":"https://example.org/card","protocol":"a2a"}},"policy":{"budget":{}}}`)},
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO `+r.Family+` (id,tag,config) VALUES (?,?,?)`, r.ID, "", string(r.Data)); err != nil {
			t.Fatal(err)
		}
	}
	return path, db
}

func repairOperations() []Operation {
	return []Operation{{Family: "routes", ID: "a", Action: "convert-target", Data: json.RawMessage(`{"models":[{"name":"gpt-4.1","upstream_model":"gpt-4.1"}]}`)}, {Family: "routes", ID: "b", Action: "delete"}, {Family: "agents", ID: "agent", Action: "remove-budget"}}
}

func TestSQLiteRepairRejectsOperationsItCannotPersist(t *testing.T) {
	path, db := oldDatabase(t)
	ops := append(repairOperations(), Operation{
		Family: "providers", ID: "p", Action: "replace",
		Data: json.RawMessage(`{"id":"p","provider_type":"openai","default_model":"updated"}`),
	})
	if _, err := GenerateSQLiteRepairs(t.Context(), db, nil, ops, false); err == nil || !strings.Contains(err.Error(), `family "providers"`) {
		t.Fatalf("export accepted an unsupported repair: %v", err)
	}
	backup := path + ".bak"
	if err := RepairSQLite(t.Context(), db, backup, nil, ops); err == nil || !strings.Contains(err.Error(), `family "providers"`) {
		t.Fatalf("repair did not reject an unsupported operation during validation: %v", err)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("invalid repair changed the backup path: %v", err)
	}
}

func TestOfflineSQLiteRepairAndRestart(t *testing.T) {
	ctx := context.Background()
	path, db := oldDatabase(t)
	ro, err := OpenSQLite(path, false)
	if err != nil {
		t.Fatal(err)
	}
	before, err := ReadSQLite(ctx, ro)
	ro.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(Inspect(before)) != 4 {
		t.Fatalf("issues = %+v", Inspect(before))
	}
	creator, err := configsqlite.Open(ctx, configsqlite.Config{SQLitePath: path}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	backend := configstore.NewBackend(creator)
	if err := schema.RegisterDefaultStores(backend); err != nil {
		t.Fatal(err)
	}
	startup := gateway.NewAgentGateway()
	if err := startup.Bootstrap(ctx, gateway.BootstrapOptions{ConfigStoreBackend: backend}); err == nil || !strings.Contains(err.Error(), "repair-architecture-config") {
		t.Fatalf("invalid startup was not rejected with recovery guidance: %v", err)
	}
	startup.Close()
	if err := RepairSQLite(ctx, db, "", nil, repairOperations()); err == nil || !strings.Contains(err.Error(), "--backup") {
		t.Fatalf("repair without a backup path: %v", err)
	}
	if err := RepairSQLite(ctx, db, path+".bak", nil, repairOperations()); err != nil {
		t.Fatal(err)
	}
	backup, err := OpenSQLite(path+".bak", false)
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	backed, err := ReadSQLite(ctx, backup)
	if err != nil {
		t.Fatal(err)
	}
	if len(Inspect(backed)) != 4 {
		t.Fatal("backup did not preserve original invalid records")
	}
	if info, _ := os.Stat(path + ".bak"); info.Mode().Perm() != 0o600 {
		t.Fatal("backup contains secrets and must be private")
	}
	// Normal schema registration and decoding work after offline repair. No
	// listener, Admin endpoint, Card fetch or data-plane startup was required.
	store, err := backend.Get(schema.StoreRoutes)
	if err != nil {
		t.Fatal(err)
	}
	manager := routecore.NewRouteConfigManager(store)
	if err := manager.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	agents, err := backend.Get(schema.StoreAgents)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agents.List(ctx); err != nil {
		t.Fatal(err)
	}
	final, err := ReadSQLite(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(final); err != nil {
		t.Fatal(err)
	}
	restarted := gateway.NewAgentGateway()
	if err := restarted.Bootstrap(ctx, gateway.BootstrapOptions{ConfigStoreBackend: backend}); err != nil {
		t.Fatalf("restart after offline repair: %v", err)
	}
	restarted.Close()
}

func TestRepairRollbackAndReferenceProtection(t *testing.T) {
	for _, tc := range []string{"trigger failure", "dangling ingress", "batch conflict"} {
		t.Run(tc, func(t *testing.T) {
			ctx := context.Background()
			path, db := oldDatabase(t)
			ops := repairOperations()
			switch tc {
			case "trigger failure":
				if _, err := db.Exec(`CREATE TRIGGER fail_agent BEFORE UPDATE ON agents BEGIN SELECT RAISE(ABORT,'injected failure'); END`); err != nil {
					t.Fatal(err)
				}
			case "dangling ingress":
				if _, err := db.Exec(`INSERT INTO routes (id,config) VALUES ('ingress','{"id":"ingress","kind":"agent","protocol":"agent","match_policy":{"path_prefix":"/agent"},"target_policy":{"agent_id":"agent"}}')`); err != nil {
					t.Fatal(err)
				}
				ops[2].Action = "delete"
			case "batch conflict":
				ops[1].Action = "convert-target"
			}
			before, err := ReadSQLite(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			if err := RepairSQLite(ctx, db, path+".bak", nil, ops); err == nil {
				t.Fatal("invalid repair committed")
			}
			after, err := ReadSQLite(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			a, _ := json.Marshal(before)
			b, _ := json.Marshal(after)
			if string(a) != string(b) {
				t.Fatal("failed repair partially committed")
			}
		})
	}
}

func TestReadOnlyInspectionDoesNotCreateDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	if _, err := OpenSQLite(path, false); err == nil {
		t.Fatal("missing input accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("inspection created input")
	}
	if _, err := Apply([]Record{{Family: "agents", ID: "a", Static: true, Data: []byte(`{"id":"a"}`)}}, []Operation{{Family: "agents", ID: "a", Action: "delete"}}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatal("database repair changed static record")
	}
}

func TestOldBudgetCanBeRepairedAfterStartupRejection(t *testing.T) {
	ctx := context.Background()
	path, db := oldDatabase(t)
	// Isolate the old budget from the other migration hazards.
	if _, err := db.Exec(`DELETE FROM routes WHERE id='b'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE routes SET config='{"id":"a","kind":"llm","protocol":"openai","match_policy":{"path_prefix":"/api"},"target_policy":{"type":"models","default_model":"gpt-4.1","model_targets":[{"name":"gpt-4.1","kind":"provider-model","provider_id":"p","upstream_model":"gpt-4.1"}]}}' WHERE id='a'`); err != nil {
		t.Fatal(err)
	}
	creator, err := configsqlite.Open(ctx, configsqlite.Config{SQLitePath: path}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	backend := configstore.NewBackend(creator)
	if err := schema.RegisterDefaultStores(backend); err != nil {
		t.Fatal(err)
	}
	models, _ := backend.Get(schema.StoreProviderModels)
	if err := models.Create(ctx, &modelcatalog.ProviderModel{ProviderID: "p", UpstreamModel: "gpt-4.1", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	startup := gateway.NewAgentGateway()
	err = startup.Bootstrap(ctx, gateway.BootstrapOptions{ConfigStoreBackend: backend})
	startup.Close()
	if err == nil || !strings.Contains(err.Error(), `agent "agent" policy.budget is unsupported`) || !strings.Contains(err.Error(), "repair-architecture-config") {
		t.Fatalf("startup error = %v", err)
	}
	if err := RepairSQLite(ctx, db, path+".bak", nil, []Operation{{Family: "agents", ID: "agent", Action: "remove-budget"}}); err != nil {
		t.Fatal(err)
	}
	restarted := gateway.NewAgentGateway()
	if err := restarted.Bootstrap(ctx, gateway.BootstrapOptions{ConfigStoreBackend: backend}); err != nil {
		t.Fatal(err)
	}
	restarted.Close()
}

func TestRepairRollsBackSilentlyIgnoredWrites(t *testing.T) {
	for _, trigger := range []string{
		`CREATE TRIGGER ignore_update BEFORE UPDATE ON routes BEGIN SELECT RAISE(IGNORE); END`,
		`CREATE TRIGGER ignore_delete BEFORE DELETE ON agents BEGIN SELECT RAISE(IGNORE); END`,
		`CREATE TRIGGER change_other AFTER UPDATE ON routes BEGIN UPDATE agents SET config=json_set(config,'$.name','Changed by trigger') WHERE id='agent'; END`,
	} {
		t.Run(trigger, func(t *testing.T) {
			ctx := context.Background()
			path, db := oldDatabase(t)
			if err := RepairSQLite(ctx, db, path+".initial.bak", nil, repairOperations()); err != nil {
				t.Fatal(err)
			}
			before, err := ReadSQLite(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(trigger); err != nil {
				t.Fatal(err)
			}
			ops := []Operation{{Family: "routes", ID: "a", Action: "replace", Data: json.RawMessage(`{"id":"a","kind":"llm","protocol":"openai","match_policy":{"path_prefix":"/changed"},"target_policy":{"type":"models","default_model":"gpt-4.1","model_targets":[{"name":"gpt-4.1","kind":"provider-model","provider_id":"p","upstream_model":"gpt-4.1"}]}}`)}}
			if !strings.Contains(trigger, "change_other") {
				ops = append(ops, Operation{Family: "agents", ID: "agent", Action: "delete"})
			}
			if err := RepairSQLite(ctx, db, path+".bak", nil, ops); err == nil || !strings.Contains(err.Error(), "persisted repair") {
				t.Fatalf("expected staged readback mismatch, got %v", err)
			}
			after, err := ReadSQLite(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			a, _ := json.Marshal(before)
			b, _ := json.Marshal(after)
			if string(a) != string(b) {
				t.Fatal("failed readback verification partially committed")
			}
		})
	}
}

func TestRepairPreservesRetainedAgentReferences(t *testing.T) {
	ctx := context.Background()
	path, db := oldDatabase(t)
	if _, err := db.Exec(`UPDATE agents SET config=json_set(config,
		'$.resources',json('{"provider_ids":["removed-provider"],"virtual_key_ids":["removed-key"]}'),
		'$.runtime.http.auth_ref','revoked-credential') WHERE id='agent'`); err != nil {
		t.Fatal(err)
	}
	if err := RepairSQLite(ctx, db, path+".bak", nil, repairOperations()); err != nil {
		t.Fatalf("retained references blocked unrelated repairs: %v", err)
	}
	records, err := ReadSQLite(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(records); err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		if r.Family == "agents" {
			for _, ref := range []string{"removed-provider", "removed-key", "revoked-credential"} {
				if !strings.Contains(string(r.Data), ref) {
					t.Fatalf("repair removed retained reference %q", ref)
				}
			}
		}
	}
	// Execution dependencies remain strong even though inventory links are weak.
	for _, refs := range []string{`{"llm_route_ids":["missing"]}`, `{"mcp_route_ids":["missing"]}`, `{"mcp_route_ids":["a"]}`} {
		candidate := append([]Record(nil), records...)
		for i, r := range candidate {
			if r.Family == "agents" {
				var obj map[string]json.RawMessage
				if err := json.Unmarshal(r.Data, &obj); err != nil {
					t.Fatal(err)
				}
				obj["routes"] = json.RawMessage(refs)
				candidate[i].Data, _ = json.Marshal(obj)
			}
		}
		if err := Validate(candidate); err == nil {
			t.Fatalf("accepted invalid route dependencies: %s", refs)
		}
	}
}

func TestRepairRollsBackProviderModelAndExtensionChanges(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"model deletion", `DELETE FROM model_configs;`},
		{"model update", `UPDATE model_configs SET data=json_set(data,'$.enabled',false);`},
		{"extension deletion", `DELETE FROM extensions;`},
		{"extension update", `UPDATE extensions SET config=json_set(config,'$.config.timeout_ms',200);`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path, db := oldDatabase(t)
			for _, sql := range []string{
				`CREATE TABLE model_configs (provider_id TEXT, upstream_model TEXT, data TEXT, PRIMARY KEY(provider_id,upstream_model))`,
				`INSERT INTO model_configs VALUES ('p','model/with/slashes','{"provider_id":"p","upstream_model":"model/with/slashes","enabled":true}')`,
				`CREATE TABLE extensions (module_id TEXT PRIMARY KEY, config TEXT)`,
				`INSERT INTO extensions VALUES ('online.agentguide.community.limiter','{"module_id":"online.agentguide.community.limiter","schema_version":1,"config":{"timeout_ms":100}}')`,
			} {
				if _, err := db.Exec(sql); err != nil {
					t.Fatal(err)
				}
			}
			before, err := ReadSQLite(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			if len(before) != 6 {
				t.Fatalf("missing configuration families: %+v", before)
			}
			for _, r := range before {
				if r.Family == "provider_models" && r.ID != `["p","model/with/slashes"]` {
					t.Fatalf("invalid composite identity: %s", r.ID)
				}
			}
			if _, err := db.Exec(`CREATE TRIGGER change_config AFTER UPDATE ON routes BEGIN ` + tc.trigger + ` END`); err != nil {
				t.Fatal(err)
			}
			if err := RepairSQLite(ctx, db, path+".bak", nil, repairOperations()); err == nil || !strings.Contains(err.Error(), "persisted repair") {
				t.Fatalf("expected cross-table readback mismatch, got %v", err)
			}
			after, err := ReadSQLite(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			a, _ := json.Marshal(before)
			b, _ := json.Marshal(after)
			if string(a) != string(b) {
				t.Fatal("cross-table changes escaped rollback")
			}
		})
	}
}

func TestLegacyCustomACPConfigRequiresExplicitOfflineRepair(t *testing.T) {
	ctx := t.Context()
	path, db := oldDatabase(t)
	if _, err := db.Exec(`DELETE FROM routes`); err != nil {
		t.Fatal(err)
	}
	const legacy = `{"id":"agent","name":"Agent","runtime":{"type":"acp","acp":{"agent_type":"codex","cwd":"/workspace","codex":{"adapter_command":"/opt/bin/codex-acp","adapter_args":["--profile","work"]}}}}`
	if _, err := db.Exec(`UPDATE agents SET config=? WHERE id='agent'`, legacy); err != nil {
		t.Fatal(err)
	}
	creator, err := configsqlite.Open(ctx, configsqlite.Config{SQLitePath: path}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	backend := configstore.NewBackend(creator)
	t.Cleanup(func() { _ = backend.Close() })
	if err := schema.RegisterDefaultStores(backend); err != nil {
		t.Fatal(err)
	}
	startup := gateway.NewAgentGateway()
	err = startup.Bootstrap(ctx, gateway.BootstrapOptions{ConfigStoreBackend: backend})
	startup.Close()
	if err == nil || !strings.Contains(err.Error(), "repair-architecture-config") {
		t.Fatalf("startup error = %v", err)
	}
	record := Record{Family: "agents", ID: "agent", Data: json.RawMessage(legacy)}
	if issues := Inspect([]Record{record}); len(issues) != 1 || issues[0].Field != "runtime.acp" {
		t.Fatalf("inspection issues = %+v", issues)
	}
	if _, err := GenerateSQLiteRepairs(ctx, db, nil, nil, false); err == nil || !strings.Contains(err.Error(), "requires explicit Agent replacement and launcher selection") {
		t.Fatalf("expected explicit launcher selection, got %v", err)
	}
	explicit := []Operation{
		{Family: "acp_launchers", ID: "custom-codex", Action: "create", Data: json.RawMessage(`{"id":"custom-codex","command":"/opt/bin/codex-acp"}`)},
		{Family: "agents", ID: "agent", Action: "replace", Data: json.RawMessage(`{"id":"agent","name":"Agent","runtime":{"type":"acp","acp":{"launcher":"custom-codex","args":["--profile","work"],"cwd":"/workspace"}}}`)},
	}
	ops, err := GenerateSQLiteRepairs(ctx, db, nil, explicit, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER ignore_agent_repair BEFORE UPDATE ON agents BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	if err := RepairSQLite(ctx, db, path+".failed.bak", nil, ops); err == nil || !strings.Contains(err.Error(), "persisted repair") {
		t.Fatalf("expected readback rejection, got %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM acp_launchers`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("launcher escaped rollback, count=%d, err=%v", count, err)
	}
	if _, err := db.Exec(`DROP TRIGGER ignore_agent_repair`); err != nil {
		t.Fatal(err)
	}
	if err := RepairSQLite(ctx, db, path+".bak", nil, ops); err != nil {
		t.Fatal(err)
	}
	restarted := gateway.NewAgentGateway()
	defer restarted.Close()
	if err := restarted.Bootstrap(ctx, gateway.BootstrapOptions{ConfigStoreBackend: backend}); err != nil {
		t.Fatal(err)
	}
	a, err := restarted.AgentManager().Get(ctx, "agent")
	if err != nil || a.Runtime.ACP.Launcher != "custom-codex" {
		t.Fatalf("migrated agent = %+v, err=%v", a, err)
	}
}

func TestSQLiteRouteDeletionAndExplicitGrantRepair(t *testing.T) {
	path, db := oldDatabase(t)
	ctx := t.Context()
	if _, err := db.Exec(`CREATE TABLE virtual_keys (id TEXT PRIMARY KEY, key TEXT UNIQUE, config TEXT, updated_at DATETIME)`); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ id, grants string }{
		{"one", `["b"]`}, {"many", `["b","a","b"]`}, {"global", `[]`},
		{"legacy", `["gone"]`}, {"mixed", `["missing","a"]`},
	} {
		data := `{"id":"` + row.id + `","key":"bearer-` + row.id + `","tag":"retain","disabled":false,"allowed_route_ids":` + row.grants + `}`
		if row.id == "legacy" || row.id == "mixed" {
			// Stored keys accept the same case variants as encoding/json.
			data = strings.Replace(data, "allowed_route_ids", "ALLOWED_ROUTE_IDS", 1)
			data = strings.Replace(data, `"disabled":false`, `"Disabled":false,"Route_Grant_Required":false`, 1)
		}
		if _, err := db.Exec(`INSERT INTO virtual_keys (id,key,config) VALUES (?,?,?)`, row.id, "bearer-"+row.id, data); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := GenerateSQLiteRepairs(ctx, db, nil, repairOperations(), false); err == nil {
		t.Fatal("unrelated historical grants were silently removed")
	}
	ops := append(repairOperations(),
		Operation{Family: "virtual_keys", ID: "legacy", Action: "prune-missing-routes"},
		Operation{Family: "virtual_keys", ID: "mixed", Action: "prune-missing-routes"})
	batch, err := GenerateSQLiteRepairs(ctx, db, nil, ops, false)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := json.Marshal(batch); strings.Contains(string(data), "bearer-") {
		t.Fatal("export leaked a bearer")
	}
	if err := RepairSQLite(ctx, db, path+".bak", nil, batch); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"one": "locked", "many": "a", "global": "all", "legacy": "locked", "mixed": "a"} {
		var data []byte
		if err := db.QueryRow(`SELECT config FROM virtual_keys WHERE id=? AND key=?`, id, "bearer-"+id).Scan(&data); err != nil {
			t.Fatal(err)
		}
		var key virtualkey.VirtualKey
		if err := json.Unmarshal(data, &key); err != nil || key.Tag != "retain" || key.Key != "bearer-"+id {
			t.Fatalf("lost identity or metadata for %q", id)
		}
		if strings.Contains(string(data), "ALLOWED_ROUTE_IDS") || (want == "locked" &&
			(strings.Contains(string(data), "Disabled") || strings.Contains(string(data), "Route_Grant_Required"))) {
			t.Errorf("stale grant fields retained for %q", id)
		}
		if key.Disabled != (want == "locked") || key.RouteGrantRequired != (want == "locked") ||
			(key.ValidateForRoute("a") == nil) != (want != "locked") || (key.ValidateForRoute("b") == nil) != (want == "all") {
			t.Errorf("wrong access for %q", id)
		}
	}
}

func TestRepairInvalidACPIdleTTL(t *testing.T) {
	ctx := t.Context()
	path, db := oldDatabase(t)
	if _, err := db.Exec("DELETE FROM routes"); err != nil {
		t.Fatal(err)
	}
	const bad = `{"id":"agent","name":"Agent","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/workspace","idle_ttl":-1}}}`
	if _, err := db.Exec("UPDATE agents SET config=? WHERE id='agent'", bad); err != nil {
		t.Fatal(err)
	}
	if issues := Inspect([]Record{{Family: "agents", ID: "agent", Data: json.RawMessage(bad)}}); len(issues) != 1 || issues[0].Field != "runtime.acp.idle_ttl" {
		t.Fatalf("inspection = %+v", issues)
	}
	fixed := strings.Replace(bad, `"idle_ttl":-1`, `"idle_ttl":0`, 1)
	err := RepairSQLite(ctx, db, path+".backup", nil, []Operation{{Family: "agents", ID: "agent", Action: "replace", Data: json.RawMessage(fixed)}})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := ReadSQLite(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(rows); err != nil {
		t.Fatal(err)
	}
}

func TestRepairAmbiguousACPPoolSettings(t *testing.T) {
	ctx := t.Context()
	path, db := oldDatabase(t)
	if _, err := db.Exec("DELETE FROM routes"); err != nil {
		t.Fatal(err)
	}
	const fixed = `{"id":"agent","name":"Agent","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/workspace","idle_ttl":0,"env":{"TOKEN":"a","token":"b"}}}}`
	for _, bad := range []string{
		strings.Replace(fixed, `"idle_ttl":0`, `"idle_ttl":123,"IDLE_TTL":0`, 1),
		strings.Replace(fixed, `"acp":{`, `"ACP":{"idle_ttl":123},"acp":{`, 1),
		strings.Replace(fixed, `"idle_ttl":0`, `"max_instances":1,"Max_Instances":20`, 1),
	} {
		if _, err := agent.DecodeStoredAgentConfig([]byte(bad)); err == nil {
			t.Errorf("ambiguous settings accepted on load")
		}
		if issues := Inspect([]Record{{Family: "agents", ID: "agent", Data: json.RawMessage(bad)}}); len(issues) == 0 {
			t.Errorf("inspection missed ambiguous settings")
		}
	}
	mixed := strings.NewReplacer(`"runtime"`, `"Runtime"`, `"acp":`, `"ACP":`, `"launcher"`, `"Launcher"`, `"idle_ttl":0`, `"Idle_TTL":-1`).Replace(fixed)
	if issues := Inspect([]Record{{Family: "agents", ID: "agent", Data: json.RawMessage(mixed)}}); len(issues) != 1 || issues[0].Field != "runtime.acp.Idle_TTL" {
		t.Fatalf("mixed-case inspection = %+v", issues)
	}
	bad := strings.Replace(fixed, `"idle_ttl":0`, `"idle_ttl":123,"IDLE_TTL":0`, 1)
	if _, err := db.Exec("UPDATE agents SET config=? WHERE id='agent'", bad); err != nil {
		t.Fatal(err)
	}
	if err := RepairSQLite(ctx, db, path+".backup", nil, []Operation{{Family: "agents", ID: "agent", Action: "replace", Data: json.RawMessage(fixed)}}); err != nil {
		t.Fatal(err)
	}
}

func TestRepairRejectsUnknownAgentFieldsBeforeCommit(t *testing.T) {
	path, db := oldDatabase(t)
	if _, err := db.Exec("DELETE FROM routes"); err != nil {
		t.Fatal(err)
	}
	const valid = `{"id":"agent","name":"Agent","runtime":{"type":"http","http":{"card_url":"https://example.org/card","protocol":"a2a"}}}`
	invalid := strings.Replace(valid, `"name":`, `"owns_service":false,"name":`, 1)
	if _, err := db.Exec("UPDATE agents SET config=?", invalid); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := configsqlite.PreflightLegacyAgentRuntime(ctx, path); err == nil {
		t.Fatal("expected startup to reject the obsolete field")
	}
	replace := func(body string) []Operation {
		return []Operation{{Family: "agents", ID: "agent", Action: "replace", Data: json.RawMessage(body)}}
	}
	if err := RepairSQLite(ctx, db, path+".bad.bak", nil, replace(invalid)); err == nil {
		t.Fatal("repair committed a definition that prevents startup")
	}
	if err := RepairSQLite(ctx, db, path+".bak", nil, replace(valid)); err != nil {
		t.Fatal(err)
	}
	if err := configsqlite.PreflightLegacyAgentRuntime(ctx, path); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyACPExportRequiresUnambiguousSettings(t *testing.T) {
	_, db := oldDatabase(t)
	if _, err := db.Exec("DELETE FROM routes"); err != nil {
		t.Fatal(err)
	}
	for _, fields := range []string{
		`"codex":{"adapter_command":"/custom","Adapter_Command":"codex-acp"}`,
		`"Codex":{"adapter_command":"/custom"}`,
		`"Agent_Type":"opencode"`,
		`"Default_Model":"private","default_model":"other"`,
	} {
		data := `{"id":"agent","name":"Writer","runtime":{"type":"acp","acp":{"agent_type":"codex","cwd":"/workspace",` + fields + `}}}`
		if _, err := db.Exec("UPDATE agents SET config=?", data); err != nil {
			t.Fatal(err)
		}
		if _, err := GenerateSQLiteRepairs(t.Context(), db, nil, nil, false); err == nil {
			t.Errorf("converted ambiguous or custom configuration %s", fields)
		}
	}
}

func TestLegacyACPExportPreservesCaseSensitiveKeys(t *testing.T) {
	_, db := oldDatabase(t)
	if _, err := db.Exec("DELETE FROM routes"); err != nil {
		t.Fatal(err)
	}
	const data = `{"id":"agent","name":"Writer","Runtime":{"Type":"acp","ACP":{"Agent_Type":"codex","Codex":{"Adapter_Args":["--verbose"]},"cwd":"/workspace","env":{"KEY":"1","key":"2"},"idle_ttl":0}}}`
	if _, err := db.Exec("UPDATE agents SET config=?", data); err != nil {
		t.Fatal(err)
	}
	ops, err := GenerateSQLiteRepairs(t.Context(), db, nil, nil, false)
	if err != nil || len(ops) != 1 {
		t.Fatalf("exported %d operations, err=%v", len(ops), err)
	}
	a, err := agent.DecodeDefinition(ops[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	cfg := a.Runtime.ACP
	if cfg == nil || cfg.Launcher != "codex" || len(cfg.Args) != 1 || cfg.Args[0] != "--verbose" ||
		cfg.IdleTTL == nil || *cfg.IdleTTL != 0 || cfg.Env["KEY"] != "1" || cfg.Env["key"] != "2" {
		t.Fatal("migration lost Agent settings")
	}
}

func TestMixedCaseAgentBudgetAndLauncherRepair(t *testing.T) {
	for _, launcher := range []string{`"Launcher":"codex"`, `"Agent_Type":"codex"`} {
		t.Run(launcher, func(t *testing.T) {
			path, db := oldDatabase(t)
			if _, err := db.Exec("DELETE FROM routes"); err != nil {
				t.Fatal(err)
			}
			data := `{"ID":"agent","name":"Writer","Runtime":{"Type":"acp","ACP":{` + launcher + `,"cwd":"/workspace","idle_ttl":0}},"Policy":{"Budget":{},"max_agent_depth":3}}`
			if _, err := db.Exec("UPDATE agents SET config=?", data); err != nil {
				t.Fatal(err)
			}
			issues := Inspect([]Record{{Family: "agents", ID: "agent", Data: json.RawMessage(data)}})
			var budget bool
			for _, issue := range issues {
				if issue.Field == "id" {
					t.Errorf("false ID conflict: %+v", issue)
				}
				budget = budget || issue.Field == "policy.budget"
			}
			if !budget {
				t.Errorf("missed unsupported budget: %+v", issues)
			}
			ops, err := GenerateSQLiteRepairs(t.Context(), db, nil, nil, false)
			if err != nil || len(ops) != 1 {
				t.Fatalf("exported %d repairs: %v", len(ops), err)
			}
			if err := RepairSQLite(t.Context(), db, path+".bak", nil, ops); err != nil {
				t.Fatal(err)
			}
			var stored []byte
			if err := db.QueryRow("SELECT config FROM agents").Scan(&stored); err != nil {
				t.Fatal(err)
			}
			a, err := agent.DecodeDefinition(stored)
			if err != nil || a.Policy.Budget != nil || a.Policy.MaxAgentDepth != 3 || a.Runtime.ACP == nil || a.Runtime.ACP.Launcher != "codex" || a.Runtime.ACP.IdleTTL == nil || *a.Runtime.ACP.IdleTTL != 0 {
				t.Fatalf("unexpected repaired Agent: %s, %v", stored, err)
			}
		})
	}
}
