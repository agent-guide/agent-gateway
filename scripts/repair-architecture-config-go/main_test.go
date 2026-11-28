package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepairScriptResolvesRelativePathsFromCaller(t *testing.T) {
	script, err := filepath.Abs("../repair-architecture-config")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	work := filepath.Join(dir, "caller directory")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE agents (id TEXT PRIMARY KEY, tag TEXT, config TEXT, created_at DATETIME, updated_at DATETIME);
		INSERT INTO agents (id, config) VALUES ('assistant',
			'{"id":"assistant","name":"Assistant","runtime":{"type":"acp","acp":{"launcher":"codex","cwd":"/workspace"}},"policy":{"budget":{}}}')`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "static.yaml"), []byte("apiVersion: gateway.agw/v1alpha1\nkind: GatewayBundle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "choices.json"), []byte(`[{"family":"agents","id":"assistant","action":"remove-budget"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--export-repairs", "./repair plan.json", "--repair", "./choices.json"},
		{"--repair", "./repair plan.json", "--backup", "../before repair.db"},
	} {
		cmd := exec.CommandContext(t.Context(), script, append([]string{"--db=../config.db", "--static-config", "./static.yaml"}, args...)...)
		cmd.Dir = work
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", args[0], err, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "before repair.db")); err != nil {
		t.Fatal(err)
	}
	var removed bool
	if err := db.QueryRow(`SELECT json_type(config, '$.policy.budget') IS NULL FROM agents WHERE id='assistant'`).Scan(&removed); err != nil || !removed {
		t.Fatalf("budget removed = %v, err = %v", removed, err)
	}
}

func TestReservedACPLauncherRepairRequiresExplicitAgentChoice(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.db")
	db := openExportFixture(t, path, []string{
		`CREATE TABLE acp_launchers(id TEXT PRIMARY KEY, config TEXT NOT NULL)`,
		`INSERT INTO acp_launchers VALUES ('codex','{"id":"codex","command":"/opt/codex-acp"}')`,
		`CREATE TABLE agents(id TEXT PRIMARY KEY, tag TEXT, config TEXT, updated_at DATETIME)`,
		`INSERT INTO agents(id, config) VALUES ('writer','{"id":"writer","name":"Writer","runtime":{"type":"acp","acp":{"launcher":"codex","cwd":"/workspace"}}}')`,
	})
	args := []string{"--db", path}
	plan := filepath.Join(dir, "repairs.json")
	export := append(append([]string(nil), args...), "--export-repairs", plan)
	var out bytes.Buffer
	if err := run(t.Context(), export, &out); err == nil || !strings.Contains(err.Error(), "reserved built-in ACP launcher name") {
		t.Fatalf("export without explicit operations: %v", err)
	}

	choices := filepath.Join(dir, "choices.json")
	const deletion = `{"family":"acp_launchers","id":"codex","action":"delete"}`
	if err := os.WriteFile(choices, []byte("["+deletion+"]"), 0o600); err != nil {
		t.Fatal(err)
	}
	export = append(export, "--repair", choices)
	if err := run(t.Context(), export, &out); err == nil || !strings.Contains(err.Error(), `agents/writer still references ACP launcher override "codex"`) {
		t.Fatalf("export without a replacement Agent: %v", err)
	}
	if _, err := db.Exec(`UPDATE agents SET config = json_set(json_remove(config, '$.runtime.acp.launcher'), '$.runtime.acp.agent_type', 'codex') WHERE id = 'writer'`); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), export, &out); err == nil || !strings.Contains(err.Error(), `agents/writer still references ACP launcher override "codex"`) {
		t.Fatalf("export with an automatically convertible Agent: %v", err)
	}
	if _, err := os.Stat(plan); !os.IsNotExist(err) {
		t.Fatalf("export file should be absent, stat error = %v", err)
	}

	const explicit = `[
		{"family":"acp_launchers","id":"site-codex","action":"create","data":{"id":"site-codex","command":"/opt/codex-acp"}},
		{"family":"agents","id":"writer","action":"replace","data":{"id":"writer","name":"Writer","runtime":{"type":"acp","acp":{"launcher":"site-codex","cwd":"/workspace"}}}},
		` + deletion + `
	]`
	if err := os.WriteFile(choices, []byte(explicit), 0o600); err != nil {
		t.Fatal(err)
	}
	static := filepath.Join(dir, "static.yaml")
	if err := os.WriteFile(static, []byte(`apiVersion: gateway.agw/v1alpha1
kind: GatewayBundle
agents:
  - id: reviewer
    name: Reviewer
    runtime: {type: acp, acp: {launcher: codex, cwd: /workspace}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), append(export, "--static-config", static), &out); err == nil || !strings.Contains(err.Error(), `agents/reviewer still references ACP launcher override "codex"`) {
		t.Fatalf("export with a static reference to the override: %v", err)
	}

	if err := run(t.Context(), export, &out); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), append(args, "--repair", plan, "--backup", path+".bak"), &out); err != nil {
		t.Fatal(err)
	}
	var id, command string
	if err := db.QueryRow(`SELECT id, json_extract(config, '$.command') FROM acp_launchers`).Scan(&id, &command); err != nil {
		t.Fatal(err)
	}
	if id != "site-codex" || command != "/opt/codex-acp" {
		t.Fatalf("stored launcher = %q with command %q", id, command)
	}
	out.Reset()
	if err := run(t.Context(), args, &out); err != nil || out.String() != "[]\n" {
		t.Fatalf("recheck = %q, err = %v", out.String(), err)
	}
}

func TestModelRepairThroughCommand(t *testing.T) {
	for _, family := range []string{"provider_models", "logical_models"} {
		for _, action := range []string{"replace", "delete"} {
			t.Run(family+"/"+action, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "config.db")
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				for _, statement := range []string{
					`CREATE TABLE providers(id TEXT PRIMARY KEY, config TEXT)`,
					`INSERT INTO providers VALUES ('p','{"id":"p","provider_type":"openai"}')`,
					`CREATE TABLE model_configs(provider_id TEXT, upstream_model TEXT, data TEXT, PRIMARY KEY(provider_id,upstream_model))`,
					`INSERT INTO model_configs VALUES ('p','m','{"provider_id":"p","upstream_model":"m","enabled":true}')`,
					`CREATE TABLE logical_models(id TEXT PRIMARY KEY, data TEXT)`,
				} {
					if _, err := db.Exec(statement); err != nil {
						t.Fatal(err)
					}
				}
				id, table := `["p","m"]`, "model_configs"
				replacement := `{"provider_id":"p","upstream_model":"m","enabled":true}`
				if family == "logical_models" {
					id, table = "shared", "logical_models"
					replacement = `{"id":"shared","candidates":[{"provider_id":"p","upstream_model":"m"}]}`
					if _, err := db.Exec(`INSERT INTO logical_models VALUES ('shared',NULL)`); err != nil {
						t.Fatal(err)
					}
				} else if _, err := db.Exec(`UPDATE model_configs SET data=NULL`); err != nil {
					t.Fatal(err)
				}
				operation := map[string]any{"family": family, "id": id, "action": action}
				if action == "replace" {
					operation["data"] = json.RawMessage(replacement)
				}
				data, err := json.Marshal([]any{operation})
				if err != nil {
					t.Fatal(err)
				}
				operations := filepath.Join(dir, "operations.json")
				if err := os.WriteFile(operations, data, 0600); err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				if err := run(t.Context(), []string{"--db", path, "--repair", operations, "--backup", path + ".bak"}, &out); err != nil {
					t.Fatalf("model repair: %v; %s", err, out.String())
				}
				var count int
				if err := db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil {
					t.Fatal(err)
				}
				want := 1
				if action == "delete" {
					want = 0
				}
				if count != want {
					t.Fatalf("row count = %d, want %d", count, want)
				}
				out.Reset()
				if err := run(t.Context(), []string{"--db", path}, &out); err != nil {
					t.Fatalf("recheck: %v; %s", err, out.String())
				}
				if _, err := os.Stat(path + ".bak"); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestConnectorRepairThroughCommand(t *testing.T) {
	for _, family := range []string{"mcp_services", "connectors"} {
		t.Run(family, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TABLE ` + family + ` (id TEXT PRIMARY KEY, tag TEXT, config TEXT, created_at DATETIME, updated_at DATETIME)`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO ` + family + `(id,tag,config) VALUES ('tools','mcp','null')`); err != nil {
				t.Fatal(err)
			}
			replacement := `{"id":"tools","name":"Tools","type":"mcp","mcp":{"transport":"stdio","command":"unused"}}`
			if family == "mcp_services" {
				replacement = `{"id":"tools","name":"Tools","transport":"stdio","command":"unused"}`
			}
			operations := filepath.Join(dir, "operations.json")
			if err := os.WriteFile(operations, []byte(fmt.Sprintf(`[{"family":%q,"id":"tools","action":"replace","data":%s}]`, family, replacement)), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--db", path, "--repair", operations, "--backup", path + ".bak"}
			if family == "mcp_services" {
				args = append(args, "--convert-connectors")
			}
			var out bytes.Buffer
			if err := run(t.Context(), args, &out); err != nil {
				t.Fatalf("connector repair command: %v; %s", err, out.String())
			}
			var stored string
			if err := db.QueryRow(`SELECT config FROM connectors WHERE id='tools'`).Scan(&stored); err != nil || !strings.Contains(stored, `"type":"mcp"`) {
				t.Fatalf("repaired connector missing: %s %v", stored, err)
			}
			if _, err := os.Stat(path + ".bak"); err != nil {
				t.Fatalf("missing backup: %v", err)
			}
		})
	}
}

func TestOfflineStaticInspectionRepairAndRecheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "static.yaml")
	original := `agents:
    - id: agent
      name: Agent
      policy:
        budget: {}
      runtime:
        http:
            card_url: https://example.org/card
            protocol: a2a
        type: http
apiVersion: gateway.agw/v1alpha1
kind: GatewayBundle
llmRoutes:
    - id: a
      kind: llm
      match_policy:
        path_prefix: /api
      protocol: openai
      target_policy:
        provider_id: p
    - id: b
      kind: llm
      match_policy:
        path_prefix: /api
      protocol: openai
      target_policy:
        provider_id: p
        provider_target:
            provider_id: q
providers:
    - id: p
      provider_type: openai
`
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"--static-config", path}, &out); err == nil {
		t.Fatal("hazards not detected")
	}
	for _, want := range []string{"ambiguous routes", "policy.budget", "conflicting provider_id", "convert-target"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in %s", want, out.String())
		}
	}
	unchanged, _ := os.ReadFile(path)
	if string(unchanged) != original {
		t.Fatal("inspection mutated static input")
	}
	ops := filepath.Join(dir, "ops.json")
	if err := os.WriteFile(ops, []byte(`[{"family":"routes","id":"a","action":"convert-target","data":{"models":[{"name":"gpt-4.1","upstream_model":"gpt-4.1"}]}},{"family":"routes","id":"b","action":"delete"},{"family":"agents","id":"agent","action":"delete"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"--static-config", path, "--target", "static", "--repair", ops, "--backup", path + ".bak"}, &out); err != nil {
		t.Fatal(err)
	}
	backed, _ := os.ReadFile(path + ".bak")
	if string(backed) != original {
		t.Fatal("backup differs from original")
	}
	out.Reset()
	if err := run(context.Background(), []string{"--static-config", path}, &out); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("recheck = %s", out.String())
	}
}

func TestCaddyJSONAndDeleteLastRoute(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "caddy.json")
	data := `{"apps":{"agent_gateway":{"providers":{"p":{"provider_type":"openai"}},"llm_routes":[{"id":"a","kind":"llm","protocol":"openai","match_policy":{"path_prefix":"/api"},"target_policy":{"provider_id":"p"}}]}},"admin":{"listen":"localhost:2019"}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	ops := filepath.Join(dir, "ops.json")
	if err := os.WriteFile(ops, []byte(`[{"family":"routes","id":"a","action":"delete"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"--static-config", path, "--caddy-json", "--target", "static", "--repair", ops, "--backup", path + ".bak"}, &out); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"--static-config", path, "--caddy-json"}, &out); err != nil {
		t.Fatal(err)
	}
	final, _ := os.ReadFile(path)
	if !strings.Contains(string(final), "localhost:2019") {
		t.Fatal("unrelated host settings lost")
	}
}

func TestRepairRequiresBackupBeforeOpeningDatabase(t *testing.T) {
	dir := t.TempDir()
	plan := filepath.Join(dir, "repairs.json")
	if err := os.WriteFile(plan, []byte(`[{"family":"routes","id":"chat","action":"delete"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(t.Context(), []string{"--db", filepath.Join(dir, "missing.db"), "--repair", plan}, &out); err == nil || !strings.Contains(err.Error(), "--backup") {
		t.Fatalf("error = %v", err)
	}
}

func TestStaticInspectionAndRepairEnforceStartupRestrictions(t *testing.T) {
	for _, tc := range []struct{ name, target, extra string }{
		{"logical route", `{"model_targets":[{"name":"chat","candidates":[{"provider_id":"p","upstream_model":"model","default":true}]}]}`, ""},
		{"virtual keys", `{"type":"models","default_model":"gpt-4.1","model_targets":[{"name":"gpt-4.1","kind":"provider-model","provider_id":"p","upstream_model":"gpt-4.1"}]}`, `,"virtualKeys":[{"id":"key","disabled":false}]`},
		{"extensions", `{"type":"models","default_model":"gpt-4.1","model_targets":[{"name":"gpt-4.1","kind":"provider-model","provider_id":"p","upstream_model":"gpt-4.1"}]}`, `,"extensions":[{"module_id":"online.agentguide.community.limiter","schema_version":1,"config":{}}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "static.json")
			route := fmt.Sprintf(`{"id":"a","kind":"llm","protocol":"openai","match_policy":{"path_prefix":"/api"},"target_policy":%s}`, tc.target)
			original := fmt.Sprintf(`{"apiVersion":"gateway.agw/v1alpha1","kind":"GatewayBundle","providers":[{"id":"p","provider_type":"openai"}],"providerModels":[{"provider_id":"p","upstream_model":"gpt-4.1","enabled":true}],"llmRoutes":[%s]%s}`, route, tc.extra)
			if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := run(context.Background(), []string{"--static-config", path}, &out); err == nil {
				t.Fatalf("invalid static config inspected as clean: %v, %s", err, out.String())
			}
			ops := filepath.Join(dir, "ops.json")
			if err := os.WriteFile(ops, []byte(`[{"family":"routes","id":"a","action":"replace","data":`+route+`}]`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := run(context.Background(), []string{"--static-config", path, "--target", "static", "--repair", ops, "--backup", path + ".bak"}, &out); err == nil {
				t.Fatalf("invalid static repair accepted: %v", err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != original {
				t.Fatal("failed static validation changed the input")
			}
			if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
				t.Fatal("invalid repair reached backup/write phase")
			}
		})
	}
}
