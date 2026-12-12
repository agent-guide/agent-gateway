package main

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExportAndApplySQLiteRepairs(t *testing.T) {
	for _, legacyConnectors := range []bool{false, true} {
		name := "sqlite"
		if legacyConnectors {
			name = "connector-conversion"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "gateway.db")
			db := openExportFixture(t, path, []string{
				`CREATE TABLE agents(id TEXT PRIMARY KEY, tag TEXT, config TEXT, updated_at DATETIME)`,
				`INSERT INTO agents (id, config) VALUES ('agent', '{"id":"agent","name":"Agent","policy":{"budget":{}},"runtime":{"type":"acp","acp":{"agent_type":"codex","cwd":"/workspace","default_model":"gpt-5","codex":{"adapter_args":["--profile","old profile"]}}}}')`,
				`INSERT INTO agents (id, config) VALUES ('open', '{"id":"open","name":"OpenCode","runtime":{"type":"acp","acp":{"agent_type":"opencode","cwd":"/workspace","default_model":"provider/model"}}}')`,
				`CREATE TABLE routes(id TEXT PRIMARY KEY, config TEXT, updated_at DATETIME)`,
				`INSERT INTO routes (id, config) VALUES ('chat', '{"id":"chat","kind":"llm","protocol":"openai","target_policy":{"type":"logical-model","model_targets":[{"name":"chat","candidates":[{"provider_id":"p","upstream_model":"m"}]}]}}')`,
				`CREATE TABLE model_configs(provider_id TEXT, upstream_model TEXT, data TEXT, PRIMARY KEY(provider_id,upstream_model))`,
				`INSERT INTO model_configs VALUES ('p','m','{"provider_id":"p","upstream_model":"m","enabled":true}')`,
			})
			args := []string{"--db", path}
			if legacyConnectors {
				if _, err := db.Exec(`CREATE TABLE mcp_services(id TEXT PRIMARY KEY, tag TEXT, config TEXT)`); err != nil {
					t.Fatal(err)
				}
				if err := run(t.Context(), append(args, "--export-repairs", path+".json"), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "--convert-connectors") {
					t.Fatalf("legacy table diagnosis: %v", err)
				}
				args = append(args, "--convert-connectors")
			}
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			plan := filepath.Join(dir, "repairs.json")
			export := append(append([]string(nil), args...), "--export-repairs", plan)
			var out bytes.Buffer
			if err := run(t.Context(), export, &out); err != nil {
				t.Fatal(err)
			}
			ops, err := readOperations(plan)
			if err != nil || len(ops) != 3 || ops[0].Action != "extract-models" || ops[1].Action != "replace" || ops[2].Action != "replace" {
				t.Fatalf("unexpected repair batch: %v, error: %v", ops, err)
			}
			if info, err := os.Stat(plan); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("unexpected export file metadata: %v, %v", info, err)
			}
			if err := run(t.Context(), export, &out); !errors.Is(err, os.ErrExist) {
				t.Fatalf("export overwrote an existing plan or returned the wrong error: %v", err)
			}
			if current, err := os.ReadFile(path); err != nil || !bytes.Equal(current, original) {
				t.Fatalf("export changed the database: %v", err)
			}
			apply := append(args, "--repair", plan, "--backup", path+".bak")
			if err := run(t.Context(), apply, &out); err != nil {
				t.Fatal(err)
			}
			for _, want := range []struct{ id, launcher, args, model string }{
				{"agent", "codex", `["--profile","old profile"]`, ""},
				{"open", "opencode", "[]", "provider/model"},
			} {
				var name, args, model string
				err := db.QueryRow(`SELECT json_extract(config, '$.runtime.acp.launcher'),
					coalesce(json_extract(config, '$.runtime.acp.args'), '[]'),
					coalesce(json_extract(config, '$.runtime.acp.default_model'), '') FROM agents WHERE id=?`, want.id).Scan(&name, &args, &model)
				if err != nil || name != want.launcher || args != want.args || model != want.model {
					t.Fatalf("Agent %s launch = %q %s (model %q), want %q %s (model %q), err = %v", want.id, name, args, model, want.launcher, want.args, want.model, err)
				}
				var tag string
				var updated bool
				err = db.QueryRow(`SELECT tag, updated_at IS NOT NULL FROM agents WHERE id=?`, want.id).Scan(&tag, &updated)
				if err != nil || tag != "acp" || !updated {
					t.Fatalf("Agent %s tag = %q, updated = %t, err = %v", want.id, tag, updated, err)
				}
			}
			out.Reset()
			if err := run(t.Context(), []string{"--db", path}, &out); err != nil || out.String() != "[]\n" {
				t.Fatalf("failed recheck: %q, %v", out.String(), err)
			}
		})
	}
}

func TestExportRejectsUnrecognizedInlineModelCandidateFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	openExportFixture(t, path, []string{
		`CREATE TABLE routes(id TEXT PRIMARY KEY, config TEXT)`,
		`INSERT INTO routes VALUES ('chat', '{"id":"chat","kind":"llm","protocol":"openai","target_policy":{"type":"logical-model","model_targets":[{"name":"chat","candidates":[{"provider_id":"p","upstream_model":"m","selection_mode":"secondary"}]}]}}')`,
	})
	plan := path + ".json"
	err := run(t.Context(), []string{"--db", path, "--export-repairs", plan}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "selection_mode") {
		t.Fatalf("export discarded an unrecognized candidate field: %v", err)
	}
	if _, err := os.Stat(plan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected repair export after validation failure: %v", err)
	}
}

func TestConnectorConversionWithStaticRouteContext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.db")
	db := openExportFixture(t, path, []string{
		`CREATE TABLE mcp_services(id TEXT PRIMARY KEY, tag TEXT, config TEXT)`,
		`INSERT INTO mcp_services VALUES ('tools', 'stdio', '{"id":"tools","name":"Tools","transport":"stdio","command":"unused"}')`,
		`CREATE TABLE agents(id TEXT PRIMARY KEY, tag TEXT, config TEXT, updated_at DATETIME)`,
		`INSERT INTO agents (id, config) VALUES ('agent',
			'{"id":"agent","name":"Agent","runtime":{"type":"acp","acp":{"agent_type":"codex","cwd":"/workspace"}},
			 "resources":{"mcp_service_ids":["tools"]},"routes":{"llm_route_ids":["static-chat"]}}')`,
		`INSERT INTO agents (id, config) VALUES ('reader',
			'{"id":"reader","name":"Reader","runtime":{"type":"builtin","builtin":{
			 "model":{"llm_route_id":"static-chat"},"tools":[{"mcp_service_id":"tools","tools":["read"]}]}},
			 "resources":{"mcp_service_ids":["tools"]},"routes":{"llm_route_ids":["static-chat"]}}')`,
	})
	const static = `apiVersion: gateway.agw/v1alpha1
kind: GatewayBundle
providerModels:
  - {provider_id: p, upstream_model: m, enabled: true}
llmRoutes:
  - id: static-chat
    protocol: openai
    match_policy: {path_prefix: /chat}
    target_policy:
      type: models
      default_model: m
      model_targets:
        - {name: m, kind: provider-model, provider_id: p, upstream_model: m}
`
	staticPath := filepath.Join(dir, "gateway.yaml")
	if err := os.WriteFile(staticPath, []byte(static), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	plan := filepath.Join(dir, "repairs.json")
	export := []string{"--db", path, "--convert-connectors", "--export-repairs", plan}
	if err := run(ctx, export, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "missing routes/static-chat") {
		t.Fatalf("export without static route context = %v", err)
	}
	if err := run(ctx, append(export, "--static-config", staticPath), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	withoutStatic := []string{"--db", path, "--convert-connectors", "--repair", plan, "--backup", path + ".invalid.bak"}
	if err := run(ctx, withoutStatic, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "missing routes/static-chat") {
		t.Fatalf("apply without static route context = %v", err)
	}
	args := []string{"--db", path, "--static-config", staticPath}
	if err := run(ctx, append(args, "--convert-connectors", "--repair", plan, "--backup", path+".bak"), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(ctx, args, &out); err != nil || out.String() != "[]\n" {
		t.Fatalf("recheck = %q, %v", out.String(), err)
	}
	var connectorID, launcherID string
	if err := db.QueryRow(`SELECT json_extract(config, '$.resources.connector_ids[0]'),
		json_extract(config, '$.runtime.acp.launcher') FROM agents WHERE id='agent'`).Scan(&connectorID, &launcherID); err != nil ||
		connectorID != "tools" || launcherID != "codex" {
		t.Fatalf("converted Agent launcher = %q, connector = %q, err = %v", launcherID, connectorID, err)
	}
	if err := db.QueryRow(`SELECT json_extract(config, '$.runtime.builtin.tools[0].connector_id')
		FROM agents WHERE id='reader'`).Scan(&connectorID); err != nil || connectorID != "tools" {
		t.Fatalf("converted builtin tool connector = %q, err = %v", connectorID, err)
	}
	if actual, err := os.ReadFile(staticPath); err != nil || string(actual) != static {
		t.Fatalf("static context changed or could not be read: %v", err)
	}
}

func TestExportRequiresExplicitRepairForAmbiguousLegacyAgent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.db")
	openExportFixture(t, path, []string{
		`CREATE TABLE agents(id TEXT PRIMARY KEY, tag TEXT, config TEXT, updated_at DATETIME)`,
		`INSERT INTO agents (id, config) VALUES ('agent', '{"id":"agent","name":"Agent","runtime":{"type":"acp","acp":{"agent_type":"codex","agent_type":"opencode","cwd":"/workspace"}}}')`,
	})
	plan := filepath.Join(dir, "repairs.json")
	args := []string{"--db", path, "--export-repairs", plan}
	if err := run(t.Context(), args, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "agents/agent record") {
		t.Fatalf("ambiguous legacy Agent export: %v", err)
	}
	if _, err := os.Stat(plan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ambiguous repair batch was written: %v", err)
	}
	choices := filepath.Join(dir, "choices.json")
	if err := os.WriteFile(choices, []byte(`[{"family":"agents","id":"agent","action":"replace","data":{"id":"agent","name":"Agent","runtime":{"type":"acp","acp":{"launcher":"codex","cwd":"/workspace"}}}}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), append(args, "--repair", choices), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}

func TestExportUsesExplicitModelAllowlist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.db")
	openExportFixture(t, path, []string{
		`CREATE TABLE routes(id TEXT PRIMARY KEY, config TEXT, updated_at DATETIME)`,
		`INSERT INTO routes VALUES ('chat', '{"id":"chat","kind":"llm","protocol":"openai","target_policy":{"provider_id":"p"}}', NULL)`,
	})
	plan := filepath.Join(dir, "repairs.json")
	args := []string{"--db", path, "--export-repairs", plan}
	if err := run(t.Context(), args, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "routes/chat") || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("missing route diagnostic: %v", err)
	}
	if _, err := os.Stat(plan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete plan published: %v", err)
	}
	choices := filepath.Join(dir, "choices.json")
	if err := os.WriteFile(choices, []byte(`[{"family":"routes","id":"chat","action":"convert-target","data":{"models":[{"name":"m","upstream_model":"m"}]}}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), append(args, "--repair", choices), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	flagPlan := filepath.Join(dir, "repairs-from-flags.json")
	if err := run(t.Context(), []string{"--db", path, "--export-repairs", flagPlan, "--allow-model", "chat=m"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	fromFile, err := os.ReadFile(plan)
	if err != nil {
		t.Fatal(err)
	}
	if fromFlag, err := os.ReadFile(flagPlan); err != nil || !bytes.Equal(fromFile, fromFlag) {
		t.Fatalf("explicit model flag produced a different batch: %v", err)
	}
	if err := run(t.Context(), []string{"--db", path, "--repair", plan, "--backup", path + ".bak"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}

func TestExportAllowsEqualsInRouteAndModel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.db")
	db := openExportFixture(t, path, []string{
		`CREATE TABLE routes(id TEXT PRIMARY KEY, config TEXT, updated_at DATETIME)`,
		`INSERT INTO routes VALUES ('chat=prod', '{"id":"chat=prod","kind":"llm","protocol":"openai","target_policy":{"provider_id":"p"}}', NULL)`,
	})
	plan := filepath.Join(dir, "repairs.json")
	var out bytes.Buffer
	if err := run(t.Context(), []string{"--db", path, "--export-repairs", plan, "--allow-model", `chat\=prod=m=revision`}, &out); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"--db", path, "--repair", plan, "--backup", path + ".bak"}, &out); err != nil {
		t.Fatal(err)
	}
	var model string
	err := db.QueryRow(`SELECT json_extract(config, '$.target_policy.model_targets[0].upstream_model') FROM routes WHERE id='chat=prod'`).Scan(&model)
	if err != nil || model != "m=revision" {
		t.Fatalf("converted upstream model = %q, err = %v", model, err)
	}
}

func TestExportConvertsRouteWithDeletedModelPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.db")
	db := openExportFixture(t, path, []string{
		`CREATE TABLE routes(id TEXT PRIMARY KEY, config TEXT, updated_at DATETIME)`,
		`INSERT INTO routes VALUES ('chat', '{"id":"chat","kind":"llm","protocol":"openai","target_policy":{"provider_id":"p"}}', NULL)`,
		`CREATE TABLE model_configs(provider_id TEXT, upstream_model TEXT, data TEXT, PRIMARY KEY(provider_id,upstream_model))`,
		`INSERT INTO model_configs VALUES ('p','m','{"provider_id":"p","upstream_model":"m","enabled":false}')`,
	})
	choices := filepath.Join(dir, "choices.json")
	if err := os.WriteFile(choices, []byte(`[{"family":"provider_models","id":"[\"p\",\"m\"]","action":"delete"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(dir, "repairs.json")
	var out bytes.Buffer
	if err := run(t.Context(), []string{"--db", path, "--export-repairs", plan, "--repair", choices, "--allow-model", "chat=m"}, &out); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"--db", path, "--repair", plan, "--backup", path + ".bak"}, &out); err != nil {
		t.Fatal(err)
	}
	var stored int
	err := db.QueryRow(`SELECT count(*) FROM model_configs WHERE provider_id='p' AND upstream_model='m'`).Scan(&stored)
	if err != nil || stored != 0 {
		t.Fatalf("route conversion recreated model policy: rows=%d, err=%v", stored, err)
	}
	var model string
	err = db.QueryRow(`SELECT json_extract(config, '$.target_policy.model_targets[0].upstream_model') FROM routes WHERE id='chat'`).Scan(&model)
	if err != nil || model != "m" {
		t.Fatalf("converted upstream model = %q, err = %v", model, err)
	}
}

func TestExportEmptyRepairBatch(t *testing.T) {
	t.Run("clean database", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "gateway.db")
		openExportFixture(t, path, nil)
		plan := filepath.Join(dir, "repairs.json")
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		export := []string{"--db", path, "--export-repairs", plan}
		var out bytes.Buffer
		if err := run(t.Context(), export, &out); err != nil || !strings.Contains(out.String(), "Exported 0 validated repair operations") {
			t.Fatalf("empty export: %q, %v", out.String(), err)
		}
		if data, err := os.ReadFile(plan); err != nil || string(data) != "[]\n" {
			t.Fatalf("exported file = %q, %v", data, err)
		}
		if err := run(t.Context(), export, &out); !errors.Is(err, os.ErrExist) {
			t.Fatalf("export to an existing filename: %v", err)
		}
		out.Reset()
		if err := run(t.Context(), []string{"--db", path, "--repair", plan}, &out); err != nil || out.String() != "[]\n" {
			t.Fatalf("empty batch recheck: %q, %v", out.String(), err)
		}
		if current, err := os.ReadFile(path); err != nil || !bytes.Equal(current, original) {
			t.Fatalf("empty batch changed the database: %v", err)
		}
	})

	t.Run("empty legacy Connector table", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "gateway.db")
		openExportFixture(t, path, []string{`CREATE TABLE mcp_services(id TEXT PRIMARY KEY, tag TEXT, config TEXT)`})
		args := []string{"--db", path}
		var out bytes.Buffer
		if err := run(t.Context(), args, &out); err == nil || !strings.Contains(out.String(), "--convert-connectors") {
			t.Fatalf("legacy layout inspection = %q, %v", out.String(), err)
		}
		if err := run(t.Context(), append(args, "--convert-connectors", "--backup", path+".bak"), &out); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := run(t.Context(), args, &out); err != nil || out.String() != "[]\n" {
			t.Fatalf("inspection after conversion = %q, %v", out.String(), err)
		}
	})

	t.Run("connector layout only", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "gateway.db")
		db := openExportFixture(t, path, []string{
			`CREATE TABLE mcp_services(id TEXT PRIMARY KEY, tag TEXT, config TEXT)`,
			`INSERT INTO mcp_services VALUES ('tools', 'mcp', '{"id":"tools","name":"Tools","transport":"stdio","command":"unused"}')`,
		})
		plan := filepath.Join(dir, "repairs.json")
		var out bytes.Buffer
		if err := run(t.Context(), []string{"--db", path, "--export-repairs", plan, "--convert-connectors"}, &out); err != nil || !strings.Contains(out.String(), "Include --convert-connectors") {
			t.Fatalf("connector conversion export: %q, %v", out.String(), err)
		}
		if data, err := os.ReadFile(plan); err != nil || string(data) != "[]\n" {
			t.Fatalf("exported file = %q, %v", data, err)
		}
		if err := run(t.Context(), []string{"--db", path, "--repair", plan, "--convert-connectors", "--backup", path + ".bak"}, &out); err != nil {
			t.Fatal(err)
		}
		var kind string
		if err := db.QueryRow(`SELECT json_extract(config, '$.type') FROM connectors WHERE id='tools'`).Scan(&kind); err != nil || kind != "mcp" {
			t.Fatalf("converted connector type = %q, %v", kind, err)
		}
	})
}

func openExportFixture(t *testing.T, path string, statements []string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, statement := range append([]string{
		`CREATE TABLE providers(id TEXT PRIMARY KEY, config TEXT)`,
		`INSERT INTO providers VALUES ('p','{"id":"p","provider_type":"openai"}')`,
	}, statements...) {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestPruneVirtualKeyGrantsThroughCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.db")
	db := openExportFixture(t, path, []string{
		`CREATE TABLE virtual_keys(id TEXT PRIMARY KEY, config TEXT, updated_at DATETIME)`,
		`INSERT INTO virtual_keys(id, config) VALUES ('team', '{"id":"team","key":"fixture","allowed_route_ids":["gone"]}')`,
	})
	choices, batch := filepath.Join(dir, "choices.json"), filepath.Join(dir, "repairs.json")
	if err := os.WriteFile(choices, []byte(`[{"family":"virtual_keys","id":"team","action":"prune-missing-routes"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, args := range [][]string{
		{"--repair", choices, "--export-repairs", batch},
		{"--repair", batch, "--target", "db", "--backup", path + ".bak"},
		{},
	} {
		if err := run(t.Context(), append([]string{"--db", path}, args...), &out); err != nil {
			t.Fatal(err)
		}
	}
	var locked bool
	if err := db.QueryRow(`SELECT json_extract(config,'$.disabled') AND json_extract(config,'$.route_grant_required') AND json_type(config,'$.allowed_route_ids') IS NULL FROM virtual_keys WHERE id='team'`).Scan(&locked); err != nil || !locked {
		t.Fatalf("key was not locked: %v", err)
	}
}
