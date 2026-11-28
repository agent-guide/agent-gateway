package ctlcmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	adminapi "github.com/agent-guide/agent-gateway/pkg/admin"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	configsqlite "github.com/agent-guide/agent-gateway/pkg/configstore/sqlite"
	"github.com/agent-guide/agent-gateway/pkg/extension"
	"github.com/agent-guide/agent-gateway/pkg/gateway"
	bundlepkg "github.com/agent-guide/agent-gateway/pkg/gateway/bundle"
)

type captureLauncherRuntime struct {
	config acpsession.Config
}

func (r *captureLauncherRuntime) ServeConfiguredTurn(_ context.Context, _ string, cfg acpsession.Config, _ acpsession.TurnRequest, emit acpsession.EventSink) error {
	r.config = cfg
	return emit(acpsession.TurnEvent{Event: agentexecution.EventDone})
}

func TestACPLaunchersApplyUpdateAndExport(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	creator, err := configsqlite.Open(ctx, configsqlite.Config{SQLitePath: filepath.Join(dir, "config.db")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = creator.Close() })
	backend := configstore.NewBackend(creator)
	if err := schema.RegisterDefaultStores(backend); err != nil {
		t.Fatal(err)
	}
	registry, err := extension.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	native := &captureLauncherRuntime{}
	g := gateway.NewAgentGateway()
	opts := gateway.BootstrapOptions{ConfigStoreBackend: backend, ExtensionRegistry: registry, ACPRuntime: native}
	if err := g.Bootstrap(ctx, opts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	handler := adminapi.NewHandler(g, nil)
	srv := httptest.NewServer(handler)
	defer srv.Close()
	checkInventory := func(want ...adminapi.ACPLauncherItem) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/acp/launchers", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("launcher inventory status = %d, body = %s", response.Code, response.Body)
		}
		var inventory struct {
			Items []struct {
				ID string `json:"id"`
				launcher.Launcher
				IsCustom *bool `json:"is_custom"`
			} `json:"items"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &inventory); err != nil {
			t.Fatal(err)
		}
		if len(inventory.Items) != len(want) {
			t.Fatalf("launcher inventory = %s, want %d items", response.Body, len(want))
		}
		for i, expected := range want {
			item := inventory.Items[i]
			if item.ID != expected.ID || item.IsCustom == nil || *item.IsCustom != expected.IsCustom ||
				item.Command != expected.Command || !slices.Equal(item.Args, expected.Args) || item.CWDFlag != expected.CWDFlag {
				t.Fatalf("launcher inventory = %s, want item %d to match %+v", response.Body, i, expected)
			}
		}
	}
	codex := adminapi.ACPLauncherItem{
		ID:       "codex",
		Launcher: launcher.Launcher{Command: "codex-acp"},
	}
	opencode := adminapi.ACPLauncherItem{
		ID:       "opencode",
		Launcher: launcher.Launcher{Command: "opencode", Args: []string{"acp"}, CWDFlag: "--cwd"},
	}
	checkInventory(codex, opencode)
	run := func(args ...string) (string, error) {
		t.Helper()
		out, _, err := executeAGWCTL(t, append([]string{"--admin-addr", srv.URL, "--output", "json"}, args...)...)
		return out, err
	}
	apply := func(path, want string) {
		t.Helper()
		out, err := run("apply", "-f", path)
		var summary gatewayApplySummary
		decodeErr := json.Unmarshal([]byte(out), &summary)
		if err != nil || decodeErr != nil || len(summary.Actions) == 0 ||
			summary.Actions[0].Kind != "acp_launcher" || summary.Actions[0].Action != want {
			t.Fatalf("apply wanted launcher action %s: %v, %v\n%s", want, err, decodeErr, out)
		}
	}
	write := func(filename, yaml string) string {
		t.Helper()
		path := filepath.Join(dir, filename)
		if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	turn := func(g *gateway.AgentGateway, id, wantCommand, wantCWDFlag string, wantArgs []string) {
		t.Helper()
		a, ok := g.AgentManager().GetSnapshot(id)
		if !ok {
			t.Fatalf("missing Agent %s", id)
		}
		runtime, err := g.RuntimeRegistry().Resolve(a.Runtime.Type)
		if err != nil {
			t.Fatal(err)
		}
		req := agentexecution.TurnRequest{Input: "check", Options: agentexecution.TurnOptions{
			Version: agentexecution.TurnOptionsVersionV1, Runtime: json.RawMessage(`{"thread_id":"one"}`),
		}}
		run, err := agentexecution.NewTurnSequencer(ctx, runtime, a, req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := run.ServeSegment(ctx, runtime, a, req, func(agentexecution.TurnEvent) error { return nil }); err != nil {
			t.Fatal(err)
		}
		wantCWD := "/workspace/" + id
		if native.config.CWD != wantCWD || native.config.CWDFlag != wantCWDFlag {
			t.Fatalf("Agent %s cwd and launcher cwd flag = %q %q, want %q %q", id, native.config.CWD, native.config.CWDFlag, wantCWD, wantCWDFlag)
		}
		if native.config.Command != wantCommand || !slices.Equal(native.config.Args, wantArgs) {
			t.Fatalf("Agent %s execution = %q %q, want %q %q", id, native.config.Command, native.config.Args, wantCommand, wantArgs)
		}
	}
	const header = `apiVersion: gateway.agw/v1alpha1
kind: GatewayBundle
`
	const initialLauncher = `acpLaunchers:
  - id: shared
    command: /opt/bin/agent
    args: [acp]
    cwd_flag: --cwd
`
	const agents = `agents:
  - id: reviewer
    name: Reviewer
    runtime:
      type: acp
      acp:
        launcher: shared
        cwd: /workspace/reviewer
        args: ["--profile", "review work"]
  - id: writer
    name: Writer
    runtime:
      type: acp
      acp:
        launcher: shared
        cwd: /workspace/writer
        args: ["--profile", "write"]
`
	apply(write("initial.yaml", header+initialLauncher+agents), "create")
	turn(g, "reviewer", "/opt/bin/agent", "--cwd", []string{"acp", "--profile", "review work"})
	turn(g, "writer", "/opt/bin/agent", "--cwd", []string{"acp", "--profile", "write"})
	const updated = header + `acpLaunchers:
  - id: shared
    command: /opt/bin/new-agent
    args: [acp, --stdio]
    cwd_flag: --workspace
`
	updatePath := write("updated.yaml", updated)
	typo := updated + `agents:
  - id: reviewer
    name: Reviewer
    runtime: {type: acp, acp: {launcher: shard, cwd: /workspace/reviewer}}
`
	if _, err := run("apply", "-f", write("unknown-launcher.yaml", typo)); err == nil || !strings.Contains(err.Error(), `references ACP launcher "shard"`) {
		t.Fatalf("apply with unknown launcher = %v", err)
	}
	turn(g, "reviewer", "/opt/bin/agent", "--cwd", []string{"acp", "--profile", "review work"})
	checkInventory(codex, opencode, adminapi.ACPLauncherItem{
		ID:       "shared",
		Launcher: launcher.Launcher{Command: "/opt/bin/agent", Args: []string{"acp"}, CWDFlag: "--cwd"},
		IsCustom: true,
	})
	if err := creator.Database().Exec("CREATE TRIGGER refuse_launcher BEFORE UPDATE ON acp_launchers BEGIN SELECT RAISE(IGNORE); END").Error; err != nil {
		t.Fatal(err)
	}
	if out, err := run("apply", "-f", updatePath); err == nil {
		t.Fatalf("ignored launcher write succeeded: %s", out)
	}
	turn(g, "reviewer", "/opt/bin/agent", "--cwd", []string{"acp", "--profile", "review work"})
	if err := creator.Database().Exec("DROP TRIGGER refuse_launcher").Error; err != nil {
		t.Fatal(err)
	}
	apply(updatePath, "update")
	checkInventory(codex, opencode, adminapi.ACPLauncherItem{
		ID:       "shared",
		Launcher: launcher.Launcher{Command: "/opt/bin/new-agent", Args: []string{"acp", "--stdio"}, CWDFlag: "--workspace"},
		IsCustom: true,
	})
	turn(g, "reviewer", "/opt/bin/new-agent", "--workspace", []string{"acp", "--stdio", "--profile", "review work"})
	turn(g, "writer", "/opt/bin/new-agent", "--workspace", []string{"acp", "--stdio", "--profile", "write"})
	apply(updatePath, "skip")
	export := filepath.Join(dir, "export.yaml")
	if out, err := run("export", "-f", export); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	b, err := bundlepkg.LoadFile(export)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.ACPLaunchers) != 1 || b.ACPLaunchers[0].ID != "shared" || b.ACPLaunchers[0].Command != "/opt/bin/new-agent" ||
		b.ACPLaunchers[0].CWDFlag != "--workspace" || len(b.Agents) != 2 {
		t.Fatalf("exported launchers = %+v, Agents = %d", b.ACPLaunchers, len(b.Agents))
	}
	apply(export, "skip")
	restarted := gateway.NewAgentGateway()
	defer restarted.Close()
	if err := restarted.Bootstrap(ctx, opts); err != nil {
		t.Fatal(err)
	}
	turn(restarted, "writer", "/opt/bin/new-agent", "--workspace", []string{"acp", "--stdio", "--profile", "write"})
	const mixed = header + `acpLaunchers:
  - id: extra
    command: /opt/bin/extra
` + agents
	apply(write("mixed.yaml", mixed), "create")
}

func TestValidateACPLaunchersRejectsDuplicateAndReservedIDs(t *testing.T) {
	const header = "apiVersion: gateway.agw/v1alpha1\nkind: GatewayBundle\nacpLaunchers:\n"
	for _, tt := range []struct{ name, content, want string }{
		{"duplicate", "  - {id: shared, command: agent}\n  - {id: shared, command: other}\n", "duplicate id"},
		{"codex", "  - {id: codex, command: other}\n", "reserved built-in name"},
		{"opencode", "  - {id: opencode, command: other}\n", "reserved built-in name"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, err := bundlepkg.DecodeYAML([]byte(header + tt.content))
			if err != nil {
				t.Fatal(err)
			}
			if err := b.ValidateForConfigStore(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validation error = %v, want %s", err, tt.want)
			}
		})
	}
}

func TestBundleRejectsACPWorkingDirectoryFieldsOnWrongObject(t *testing.T) {
	const header = "apiVersion: gateway.agw/v1alpha1\nkind: GatewayBundle\n"
	for _, tc := range []struct {
		name, body, field string
	}{
		{
			name:  "launcher directory",
			body:  "acpLaunchers:\n  - {id: shared, command: agent, cwd: /workspace}\n",
			field: "cwd",
		},
		{
			name: "agent flag",
			body: `agents:
  - id: reviewer
    name: Reviewer
    runtime: {type: acp, acp: {launcher: shared, cwd: /workspace, cwd_flag: --cwd}}
`,
			field: "cwd_flag",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := bundlepkg.DecodeYAML([]byte(header + tc.body))
			if err == nil || !strings.Contains(err.Error(), `unknown field "`+tc.field+`"`) {
				t.Fatalf("decode error = %v, want unknown field %q", err, tc.field)
			}
		})
	}
}
