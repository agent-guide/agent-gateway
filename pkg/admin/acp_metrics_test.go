package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	usagesqlite "github.com/agent-guide/agent-gateway/internal/observability/persistence/sqlite"
	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/acp"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	configsqlite "github.com/agent-guide/agent-gateway/pkg/configstore/sqlite"
)

func TestACPMetricsLauncherID(t *testing.T) {
	creator, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = creator.Close() })
	db := creator.Database()
	if err := usagesqlite.MigrateUsageTables(db); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`ALTER TABLE acp_usage_events RENAME COLUMN launcher_id TO agent_type`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`ALTER TABLE acp_usage_events ADD COLUMN service_id TEXT`).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := db.Exec(`INSERT INTO acp_usage_events (event_id, span_id, started_at, finished_at, agent_type, operation, service_id)
		VALUES (?, ?, ?, ?, 'codex', 'turn', 'legacy-service')`, "historical", "span-old", now.UnixMilli(), now.UnixMilli()).Error; err != nil {
		t.Fatal(err)
	}
	if err := usagesqlite.MigrateUsageTables(db); err != nil {
		t.Fatal(err)
	}
	var legacyServiceID string
	if err := db.Raw(`SELECT service_id FROM acp_usage_events WHERE event_id = 'historical'`).Row().Scan(&legacyServiceID); err != nil || legacyServiceID != "legacy-service" {
		t.Fatalf("retained ACP service ID = %q, err = %v", legacyServiceID, err)
	}
	if err := usagesqlite.InsertACPUsageEvent(db, usage.ACPUsageEvent{
		InteractionEvent: usage.InteractionEvent{
			EventID: "current", SpanID: "span-new", StartedAt: now, FinishedAt: now,
			RouteKind: "agent", RouteProtocol: "at", RuntimeType: "acp",
		},
		LauncherID: "coding-agent", Operation: "turn", PermissionRequestID: "permission-current",
	}); err != nil {
		t.Fatal(err)
	}

	h := NewHandler(nil, nil)
	h.usageQuery = usagesqlite.NewUsageQueries(db)
	t.Run("unified permission filter", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/metrics/interactions?permission_request_id=permission-current", nil))
		var response usage.EventListResponse
		if err := json.Unmarshal(w.Body.Bytes(), &response); w.Code != http.StatusOK || err != nil {
			t.Fatalf("status = %d, decode error = %v, body = %s", w.Code, err, w.Body)
		}
		if len(response.Items) != 1 || response.Items[0]["event_id"] != "current" {
			t.Fatalf("response = %s, want only the matching permission event", w.Body)
		}
	})
	for _, tt := range []struct {
		endpoint string
		query    string
		field    string
		want     string
	}{
		{"events", "launcher_id=codex", "launcher_id", "codex"},
		{"events", "launcher_id=coding-agent", "launcher_id", "coding-agent"},
		{"timeseries", "group_by=launcher_id&launcher_id=codex", "group_value", "codex"},
		{"breakdown", "group_by=launcher_id&launcher_id=coding-agent", "group_value", "coding-agent"},
		{"breakdown", "group_by=launcher_id&launcher_id=codex", "group_value", "codex"},
	} {
		t.Run(tt.endpoint+"/"+tt.want, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/metrics/acp/"+tt.endpoint+"?"+tt.query, nil))
			var response struct {
				GroupBy string           `json:"group_by"`
				Items   []map[string]any `json:"items"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); w.Code != http.StatusOK || err != nil {
				t.Fatalf("status = %d, decode error = %v, body = %s", w.Code, err, w.Body)
			}
			if len(response.Items) != 1 || response.Items[0][tt.field] != tt.want {
				t.Fatalf("response = %s, want one row with %s=%s", w.Body, tt.field, tt.want)
			}
			if tt.field == "group_value" && response.GroupBy != "launcher_id" {
				t.Fatalf("group_by = %q, want launcher_id", response.GroupBy)
			}
			if _, exists := response.Items[0]["agent_type"]; exists {
				t.Fatalf("response exposes the old launcher column: %s", w.Body)
			}
			if _, exists := response.Items[0]["service_id"]; exists {
				t.Fatalf("response exposes the old ACP service ID: %s", w.Body)
			}
		})
	}
}

func TestPrometheusIncludesACPPool(t *testing.T) {
	manager, err := acpsession.NewManagerWithPool(acp.PoolConfig{MaxTotalInstances: 9})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	h := &Handler{acpRuntimeManager: manager}
	rec := httptest.NewRecorder()
	h.handlePrometheusMetrics(rec, httptest.NewRequest("GET", "/admin/metrics/prometheus", nil))
	for _, metric := range []string{
		"instances 0",
		"instances_active 0",
		"instances_idle 0",
		"instances_starting 0",
		"instances_reading 0",
		"instances_closing 0",
		"max_total_instances 9",
		"capacity_rejections_total 0",
		"initialize_failures_total 0",
	} {
		if !strings.Contains(rec.Body.String(), "\nagentgateway_acp_"+metric+"\n") {
			t.Errorf("missing %q", metric)
		}
	}
}
