package sqlite

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	configsqlite "github.com/agent-guide/agent-gateway/pkg/configstore/sqlite"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"gorm.io/gorm"
)

func TestUsageFinalizedHasNoSQLDefault(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}

	err = db.Exec(`INSERT INTO llm_usage_events (event_id, span_id, started_at, finished_at) VALUES (?, ?, ?, ?)`,
		"missing-usage-finalized", "span-1", int64(1), int64(2)).Error
	if err == nil {
		t.Fatal("insert without usage_finalized succeeded, want NOT NULL failure")
	}
}

func TestMigrateLegacyUsageColumnsPreservesPopulatedFields(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatal(err)
	}
	statements := []string{
		`ALTER TABLE acp_usage_events RENAME COLUMN launcher_id TO agent_type`,
		`ALTER TABLE acp_usage_events ADD COLUMN service_id TEXT`,
		`CREATE INDEX idx_acp_events_service ON acp_usage_events (service_id, started_at)`,
		`INSERT INTO acp_usage_events (event_id, span_id, started_at, finished_at, agent_type, service_id)
			VALUES ('old-acp', 'span', 1, 2, 'opencode', '')`,
		`ALTER TABLE mcp_usage_events ADD COLUMN presented_tool_name TEXT`,
		`ALTER TABLE mcp_usage_events ADD COLUMN executed_tool_name TEXT`,
		`ALTER TABLE mcp_usage_events ADD COLUMN execution_mode TEXT`,
		`ALTER TABLE mcp_usage_events ADD COLUMN policy_action TEXT`,
		`INSERT INTO mcp_usage_events (event_id, span_id, started_at, finished_at, service_id, presented_tool_name, execution_mode)
			VALUES ('old-mcp', 'span', 1, 2, 'docs', 'published', '')`,
	}
	for _, statement := range statements {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := MigrateUsageTables(db); err != nil {
			t.Fatal(err)
		}
	}
	var remaining []string
	if err := db.Raw(`SELECT name FROM pragma_table_info('mcp_usage_events')
		WHERE name IN ('presented_tool_name', 'executed_tool_name', 'execution_mode', 'policy_action')`).Scan(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(remaining, []string{"presented_tool_name"}) {
		t.Fatalf("remaining MCP columns = %v", remaining)
	}
	var presented string
	if err := db.Raw(`SELECT presented_tool_name FROM mcp_usage_events WHERE event_id = 'old-mcp'`).Row().Scan(&presented); err != nil || presented != "published" {
		t.Fatalf("populated value = %q, err = %v", presented, err)
	}
	var acpLegacyObjects int
	if err := db.Raw(`SELECT (SELECT count(*) FROM pragma_table_info('acp_usage_events') WHERE name IN ('agent_type', 'service_id')) +
		(SELECT count(*) FROM sqlite_master WHERE name = 'idx_acp_events_service')`).Row().Scan(&acpLegacyObjects); err != nil || acpLegacyObjects != 0 {
		t.Fatalf("legacy ACP columns or index count = %d, err = %v", acpLegacyObjects, err)
	}
	query := NewUsageQueries(db)
	acp, err := query.ListEvents("acp", usage.EventListOptions{Filters: map[string]string{"launcher_id": "opencode"}})
	if err != nil || len(acp.Items) != 1 || acp.Items[0]["event_id"] != "old-acp" {
		t.Fatalf("ACP events = %#v, err = %v", acp.Items, err)
	}
	mcp, err := query.ListEvents("mcp", usage.EventListOptions{})
	if err != nil || len(mcp.Items) != 1 || mcp.Items[0]["service_id"] != "docs" {
		t.Fatalf("MCP events = %#v, err = %v", mcp.Items, err)
	}
	if _, legacy := mcp.Items[0]["presented_tool_name"]; legacy {
		t.Fatal("MCP event response exposes a retained legacy column")
	}
}

func TestUsageMigrationKeepsMetricsAvailableWhenLegacyCleanupIsBlocked(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`ALTER TABLE acp_usage_events RENAME COLUMN launcher_id TO agent_type`,
		`ALTER TABLE acp_usage_events ADD COLUMN service_id TEXT`,
		`CREATE INDEX idx_acp_events_service ON acp_usage_events (service_id, started_at)`,
		`CREATE VIEW acp_service_report AS SELECT service_id, agent_type FROM acp_usage_events`,
		`ALTER TABLE mcp_usage_events ADD COLUMN presented_tool_name TEXT`,
		`ALTER TABLE mcp_usage_events ADD COLUMN executed_tool_name TEXT`,
		`CREATE VIEW mcp_tool_report AS SELECT presented_tool_name FROM mcp_usage_events`,
		`INSERT INTO acp_usage_events (event_id, span_id, started_at, finished_at, agent_type) VALUES ('old-acp', 'span', 1, 2, 'codex')`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := MigrateUsageTables(db); err != nil {
		t.Fatal(err)
	}
	var viewRows, indexes int
	if err := db.Raw(`SELECT COUNT(*) FROM acp_service_report WHERE service_id IS NULL AND launcher_id = 'codex'`).Row().Scan(&viewRows); err != nil || viewRows != 1 {
		t.Fatalf("legacy report rows = %d, error = %v", viewRows, err)
	}
	if err := db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_acp_events_service'`).Row().Scan(&indexes); err != nil || indexes != 1 {
		t.Fatalf("legacy index count = %d, error = %v", indexes, err)
	}
	mcpColumns, err := tableColumns(db, "mcp_usage_events")
	if err != nil || !slices.Contains(mcpColumns, "presented_tool_name") || slices.Contains(mcpColumns, "executed_tool_name") {
		t.Fatalf("MCP columns after cleanup = %v, error = %v", mcpColumns, err)
	}
	now := time.Now().UTC()
	if err := InsertACPUsageEvent(db, usage.ACPUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "new-acp", SpanID: "new-span", StartedAt: now, FinishedAt: now},
		LauncherID:       "codex",
	}); err != nil {
		t.Fatal(err)
	}
	q := NewUsageQueries(db)
	options := usage.EventListOptions{Filters: map[string]string{"launcher_id": "codex"}}
	events, err := q.ListEvents("acp", options)
	if err != nil || len(events.Items) != 2 {
		t.Fatalf("ACP events = %#v, error = %v", events.Items, err)
	}

	for _, statement := range []string{
		`DROP VIEW acp_service_report`,
		`DROP INDEX idx_acp_events_service`,
		`CREATE INDEX idx_acp_events_service ON mcp_usage_events (started_at)`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := MigrateUsageTables(db); err != nil {
		t.Fatal(err)
	}
	columns, err := tableColumns(db, "acp_usage_events")
	if err != nil || slices.Contains(columns, "service_id") {
		t.Fatalf("ACP columns after retry = %v, error = %v", columns, err)
	}
	if err := db.Raw(`SELECT COUNT(*) FROM pragma_index_list('mcp_usage_events') WHERE name = 'idx_acp_events_service'`).Row().Scan(&indexes); err != nil || indexes != 1 {
		t.Fatalf("unrelated MCP index count = %d, error = %v", indexes, err)
	}
}

func TestUsageWriterColumnsMatchSchema(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}

	for _, tt := range []struct {
		table   string
		columns []string
	}{
		{table: "llm_usage_events", columns: llmUsageInsertColumns},
		{table: "mcp_usage_events", columns: mcpUsageInsertColumns},
		{table: "acp_usage_events", columns: acpUsageInsertColumns},
		{table: "builtin_usage_events", columns: builtinUsageInsertColumns},
		{table: "a2a_usage_events", columns: a2aUsageInsertColumns},
	} {
		t.Run(tt.table, func(t *testing.T) {
			got, err := tableColumns(db, tt.table)
			if err != nil {
				t.Fatalf("tableColumns() error = %v", err)
			}
			if !slices.Equal(got, tt.columns) {
				t.Fatalf("writer columns do not match schema\nschema: %#v\nwriter: %#v", got, tt.columns)
			}
		})
	}
}

func tableColumns(db interface {
	Raw(string, ...any) *gorm.DB
}, table string) ([]string, error) {
	rows, err := db.Raw("PRAGMA table_info(" + table + ")").Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultValue, &pk); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// legacyLLMUsageEventsDDL is the pre-v0.4 llm_usage_events shape: usage_finalized
// carries a SQL default and agent_id does not exist yet.
const legacyLLMUsageEventsDDL = `CREATE TABLE llm_usage_events (
	event_id TEXT PRIMARY KEY, trace_id TEXT, span_id TEXT NOT NULL, parent_span_id TEXT,
	agent_depth INTEGER NOT NULL DEFAULT 0, started_at INTEGER NOT NULL, finished_at INTEGER NOT NULL,
	route_id TEXT, route_kind TEXT NOT NULL DEFAULT 'llm', route_protocol TEXT, virtual_key_id TEXT,
	success INTEGER NOT NULL DEFAULT 0, status_code INTEGER, error_type TEXT, latency_ms INTEGER,
	llm_api TEXT, api_operation TEXT, provider_id TEXT, provider_type TEXT,
	logical_model TEXT, upstream_model TEXT, credential_source TEXT, credential_id TEXT,
	stream INTEGER NOT NULL DEFAULT 0, input_tokens INTEGER, output_tokens INTEGER, total_tokens INTEGER,
	usage_finalized INTEGER NOT NULL DEFAULT 1, request_tool_count INTEGER NOT NULL DEFAULT 0,
	request_tool_names TEXT, tool_call_count INTEGER NOT NULL DEFAULT 0, tool_names TEXT
)`

func TestMigrateUsageTablesRebuildsLegacyLLMTable(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if err := db.Exec(legacyLLMUsageEventsDDL).Error; err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	if err := db.Exec(`INSERT INTO llm_usage_events (event_id, span_id, started_at, finished_at, route_id, input_tokens) VALUES (?, ?, ?, ?, ?, ?)`,
		"legacy-1", "s1", int64(1), int64(2), "r1", 7).Error; err != nil {
		t.Fatalf("seed legacy row: %v", err)
	}

	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}

	hasDefault, err := columnHasDefault(db, "llm_usage_events", "usage_finalized")
	if err != nil {
		t.Fatalf("columnHasDefault() error = %v", err)
	}
	if hasDefault {
		t.Fatal("usage_finalized still carries a SQL default after migration")
	}

	// The rebuild must carry the pre-existing rows and their values across, and
	// the column list must still match what the writer inserts.
	got, err := tableColumns(db, "llm_usage_events")
	if err != nil {
		t.Fatalf("tableColumns() error = %v", err)
	}
	if !slices.Equal(got, llmUsageInsertColumns) {
		t.Fatalf("columns after rebuild = %#v, want %#v", got, llmUsageInsertColumns)
	}
	var row struct {
		EventID     string
		InputTokens int
	}
	if err := db.Raw(`SELECT event_id, input_tokens FROM llm_usage_events`).Scan(&row).Error; err != nil {
		t.Fatalf("read migrated row: %v", err)
	}
	if row.EventID != "legacy-1" || row.InputTokens != 7 {
		t.Fatalf("migrated row = %#v, want legacy-1 with input_tokens=7", row)
	}

	// The indexes dropped along with the old table must be back.
	var indexCount int64
	if err := db.Raw(`SELECT count(*) FROM sqlite_master WHERE type='index' AND tbl_name='llm_usage_events' AND name LIKE 'idx_llm_events_%'`).Scan(&indexCount).Error; err != nil {
		t.Fatalf("count indexes: %v", err)
	}
	if indexCount != 8 {
		t.Fatalf("llm_usage_events indexes = %d, want 8", indexCount)
	}

	// Migration is idempotent: a second pass is a no-op, not a second rebuild.
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("second MigrateUsageTables() error = %v", err)
	}
	var rowCount int64
	if err := db.Raw(`SELECT count(*) FROM llm_usage_events`).Scan(&rowCount).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rowCount != 1 {
		t.Fatalf("rows after second migration = %d, want 1", rowCount)
	}
}

func TestMigrateUsageTablesAddsCommonIdentityToPreM1Schema(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{InteractionEvent: usage.InteractionEvent{EventID: "legacy-llm", SpanID: "s1", StartedAt: now, FinishedAt: now, RouteKind: "llm"}}); err != nil {
		t.Fatal(err)
	}
	if err := InsertMCPUsageEvent(db, usage.MCPUsageEvent{InteractionEvent: usage.InteractionEvent{EventID: "legacy-mcp", SpanID: "s2", StartedAt: now, FinishedAt: now, RouteKind: "mcp"}}); err != nil {
		t.Fatal(err)
	}
	if err := InsertACPUsageEvent(db, usage.ACPUsageEvent{InteractionEvent: usage.InteractionEvent{EventID: "legacy-acp", SpanID: "s3", StartedAt: now, FinishedAt: now, RouteKind: "acp"}}); err != nil {
		t.Fatal(err)
	}
	if err := InsertBuiltinUsageEvent(db, usage.BuiltinUsageEvent{InteractionEvent: usage.InteractionEvent{EventID: "legacy-builtin", SpanID: "s4", StartedAt: now, FinishedAt: now, RouteKind: "builtin"}}); err != nil {
		t.Fatal(err)
	}

	// Remove the M1-only indexes and columns to construct an on-disk pre-M1
	// shape while retaining representative legacy rows.
	for _, index := range []string{
		"idx_llm_events_run", "idx_llm_events_runtime", "idx_mcp_events_run", "idx_mcp_events_runtime",
		"idx_acp_events_run", "idx_acp_events_runtime", "idx_builtin_events_run", "idx_builtin_events_runtime",
	} {
		if err := db.Exec("DROP INDEX " + index).Error; err != nil {
			t.Fatalf("drop %s: %v", index, err)
		}
	}
	for _, stmt := range []string{
		"ALTER TABLE llm_usage_events DROP COLUMN run_id", "ALTER TABLE llm_usage_events DROP COLUMN runtime_type",
		"ALTER TABLE mcp_usage_events DROP COLUMN run_id", "ALTER TABLE mcp_usage_events DROP COLUMN runtime_type",
		"ALTER TABLE acp_usage_events DROP COLUMN run_id", "ALTER TABLE acp_usage_events DROP COLUMN runtime_type",
		"ALTER TABLE builtin_usage_events DROP COLUMN runtime_type",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("construct pre-M1 schema with %q: %v", stmt, err)
		}
	}
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables(pre-M1) error = %v", err)
	}
	for _, table := range []string{"llm_usage_events", "mcp_usage_events", "acp_usage_events", "builtin_usage_events"} {
		cols, err := tableColumns(db, table)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(cols, "run_id") || !slices.Contains(cols, "runtime_type") {
			t.Fatalf("%s common columns = %#v", table, cols)
		}
		var count int64
		if err := db.Raw(fmt.Sprintf("SELECT count(*) FROM %s WHERE run_id IS NULL AND runtime_type IS NULL", table)).Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("%s legacy null identity rows = %d, want 1", table, count)
		}
	}
}

func TestUsageCommonIdentityMixedRowsAndQueryPlans(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, ev := range []usage.LLMUsageEvent{
		{InteractionEvent: usage.InteractionEvent{EventID: "direct", SpanID: "direct-span", StartedAt: now, FinishedAt: now, RouteKind: "llm"}},
		{InteractionEvent: usage.InteractionEvent{EventID: "agent", SpanID: "agent-span", StartedAt: now, FinishedAt: now, RouteKind: "llm", AgentID: "a1", RunID: "run-common", RuntimeType: "builtin"}},
	} {
		if err := InsertLLMUsageEvent(db, ev); err != nil {
			t.Fatal(err)
		}
	}
	q := NewUsageQueries(db)
	for _, filter := range []map[string]string{{"run_id": "run-common"}, {"runtime_type": "builtin"}, {"agent_id": "a1"}} {
		events, err := q.ListEvents("llm", usage.EventListOptions{Filters: filter})
		if err != nil {
			t.Fatal(err)
		}
		if len(events.Items) != 1 || events.Items[0]["event_id"] != "agent" {
			t.Fatalf("filter %v events = %#v", filter, events.Items)
		}
		interactions, err := q.ListInteractions(usage.EventListOptions{Filters: filter})
		if err != nil {
			t.Fatal(err)
		}
		if len(interactions.Items) != 1 || interactions.Items[0]["event_id"] != "agent" {
			t.Fatalf("filter %v interactions = %#v", filter, interactions.Items)
		}
	}
	all, err := q.ListInteractions(usage.EventListOptions{})
	if err != nil || len(all.Items) != 2 {
		t.Fatalf("mixed interactions = %#v, error = %v", all.Items, err)
	}
	for _, item := range all.Items {
		if item["event_id"] == "direct" && (item["run_id"] != nil || item["runtime_type"] != nil || item["agent_id"] != nil) {
			t.Fatalf("direct row gained Agent identity = %#v", item)
		}
	}

	for _, tt := range []struct{ filter, index string }{
		{"run_id = 'run-common'", "idx_llm_events_run"},
		{"runtime_type = 'builtin'", "idx_llm_events_runtime"},
	} {
		rows, err := q.rawItems("EXPLAIN QUERY PLAN SELECT * FROM llm_usage_events WHERE " + tt.filter + " ORDER BY started_at DESC")
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 || !strings.Contains(fmt.Sprint(rows[0]["detail"]), tt.index) {
			t.Fatalf("query plan for %s = %#v, want %s", tt.filter, rows, tt.index)
		}
	}

	for _, tt := range []struct {
		filter  string
		value   string
		indexes []string
	}{
		{"run_id = ?", "run-common", []string{"idx_llm_events_run", "idx_mcp_events_run", "idx_acp_events_run", "idx_builtin_events_run"}},
		{"runtime_type = ?", "builtin", []string{"idx_llm_events_runtime", "idx_mcp_events_runtime", "idx_acp_events_runtime", "idx_builtin_events_runtime"}},
	} {
		rows, err := q.rawItems("EXPLAIN QUERY PLAN "+interactionListBaseQuery()+" WHERE "+tt.filter+" ORDER BY started_at DESC", tt.value)
		if err != nil {
			t.Fatal(err)
		}
		details := fmt.Sprint(rows)
		for _, index := range tt.indexes {
			if !strings.Contains(details, index) {
				t.Fatalf("interaction query plan for %s = %s, want %s", tt.filter, details, index)
			}
		}
	}
}

func TestUsageAgentIDRoundTrip(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}
	now := time.Now().UTC()
	// One event tagged with an agent, one without.
	if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "ag-1", SpanID: "s1", StartedAt: now, FinishedAt: now, RouteID: "r1", RouteKind: "llm", Success: true, StatusCode: 200, AgentID: "coding-agent"},
		LLMAPI:           "openai", ProviderID: "p1",
	}); err != nil {
		t.Fatalf("insert tagged: %v", err)
	}
	if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "ag-2", SpanID: "s2", StartedAt: now, FinishedAt: now, RouteID: "r2", RouteKind: "llm", Success: true, StatusCode: 200},
		LLMAPI:           "openai", ProviderID: "p1",
	}); err != nil {
		t.Fatalf("insert untagged: %v", err)
	}
	q := NewUsageQueries(db)
	events, err := q.ListEvents("llm", usage.EventListOptions{Limit: 10, Filters: map[string]string{"agent_id": "coding-agent"}})
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}
	if len(events.Items) != 1 || events.Items[0]["event_id"] != "ag-1" {
		t.Fatalf("agent filter = %#v, want only ag-1", events.Items)
	}
	interactions, err := q.ListInteractions(usage.EventListOptions{Limit: 10, Filters: map[string]string{"agent_id": "coding-agent"}})
	if err != nil {
		t.Fatalf("ListInteractions() error = %v", err)
	}
	if len(interactions.Items) != 1 || interactions.Items[0]["agent_id"] != "coding-agent" {
		t.Fatalf("interactions agent filter = %#v, want only coding-agent", interactions.Items)
	}
}

func TestBuiltinRunCorrelationRoundTrip(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}
	now := time.Now().UTC()
	ev := usage.BuiltinUsageEvent{
		InteractionEvent: usage.InteractionEvent{
			EventID: "builtin-resume", TraceID: "0123456789abcdef0123456789abcdef", SpanID: "0123456789abcdef",
			StartedAt: now, FinishedAt: now.Add(100 * time.Millisecond), RouteID: "builtin:gated:turn", RouteKind: "builtin",
			Success: true, StatusCode: 200, LatencyMS: 100,
		},
		Operation: "resume", SessionID: "session-1", RunID: "run-1", PermissionRequestID: "perm-1",
		LinkTraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", LinkSpanID: "bbbbbbbbbbbbbbbb", ResultStatus: "success",
	}
	if err := InsertBuiltinUsageEvent(db, ev); err != nil {
		t.Fatalf("InsertBuiltinUsageEvent() error = %v", err)
	}
	expired := ev
	expired.EventID = "builtin-expire"
	expired.TraceID = "cccccccccccccccccccccccccccccccc"
	expired.SpanID = "dddddddddddddddd"
	expired.Operation = "permission_expire"
	expired.ResultStatus = "expired"
	expired.LatencyMS = 0
	if err := InsertBuiltinUsageEvent(db, expired); err != nil {
		t.Fatalf("InsertBuiltinUsageEvent(expired) error = %v", err)
	}
	q := NewUsageQueries(db)
	events, err := q.ListEvents("builtin", usage.EventListOptions{Limit: 10, Filters: map[string]string{"run_id": "run-1"}})
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}
	if len(events.Items) != 2 || events.Items[0]["permission_request_id"] != "perm-1" || events.Items[0]["link_trace_id"] != ev.LinkTraceID {
		t.Fatalf("builtin event correlation = %#v", events.Items)
	}
	summary, err := q.Summary()
	if err != nil {
		t.Fatalf("Summary() error = %v", err)
	}
	if summary.Builtin.RequestCount != 1 || summary.Builtin.SuccessCount != 1 || summary.Builtin.AvgLatencyMS != 100 {
		t.Fatalf("builtin summary = %+v, want only the real resume request", summary.Builtin)
	}
	interactionSummary, err := q.InteractionsSummary(usage.BreakdownOptions{GroupBy: "route_kind", Limit: 10})
	if err != nil {
		t.Fatalf("InteractionsSummary() error = %v", err)
	}
	if len(interactionSummary.Items) != 1 || interactionSummary.Items[0]["request_count"] != int64(1) {
		t.Fatalf("interaction summary = %#v, want expire excluded", interactionSummary.Items)
	}
	interactions, err := q.ListInteractions(usage.EventListOptions{Limit: 10, Filters: map[string]string{"run_id": "run-1"}})
	if err != nil {
		t.Fatalf("ListInteractions() error = %v", err)
	}
	if len(interactions.Items) != 2 || interactions.Items[0]["run_id"] != "run-1" || interactions.Items[0]["permission_request_id"] != "perm-1" || interactions.Items[0]["link_span_id"] != ev.LinkSpanID {
		t.Fatalf("interaction correlation = %#v", interactions.Items)
	}
}

func TestSharedLLMAttributionUsesDurableIdentity(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}
	now := time.Now().UTC()
	// Tagged event for the agent.
	if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "tagged", SpanID: "s1", StartedAt: now, FinishedAt: now, RouteID: "r-owned", RouteKind: "llm", Success: true, StatusCode: 200, AgentID: "coding-agent"},
		LLMAPI:           "openai", ProviderID: "p1",
	}); err != nil {
		t.Fatalf("insert tagged: %v", err)
	}
	// Direct traffic on a shared route has no Agent identity.
	if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "untagged-owned", SpanID: "s2", StartedAt: now, FinishedAt: now, RouteID: "r-owned", RouteKind: "llm", Success: true, StatusCode: 200},
		LLMAPI:           "openai", ProviderID: "p1",
	}); err != nil {
		t.Fatalf("insert untagged owned: %v", err)
	}
	// Unrelated event the agent must never see.
	if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "foreign", SpanID: "s3", StartedAt: now, FinishedAt: now, RouteID: "r-other", RouteKind: "llm", Success: true, StatusCode: 200},
		LLMAPI:           "openai", ProviderID: "p1",
	}); err != nil {
		t.Fatalf("insert foreign: %v", err)
	}

	if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "other-agent", SpanID: "s4", StartedAt: now, FinishedAt: now, RouteID: "r-owned", RouteKind: "llm", Success: true, StatusCode: 200, AgentID: "another-agent"},
		LLMAPI:           "openai", ProviderID: "p1",
	}); err != nil {
		t.Fatal(err)
	}

	q := NewUsageQueries(db)
	filter := &usage.AttributionFilter{AgentID: "coding-agent", RouteIDs: []string{"r-owned"}}

	events, err := q.ListEvents("llm", usage.EventListOptions{Limit: 10, Attribution: filter})
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}
	got := map[string]bool{}
	for _, item := range events.Items {
		got[item["event_id"].(string)] = true
	}
	if !got["tagged"] || len(got) != 1 {
		t.Fatalf("attribution fallback events = %#v, want only tagged", got)
	}

	// Every Agent aggregate must exclude direct and other-Agent traffic.
	breakdown, err := q.LLMBreakdown(usage.BreakdownOptions{GroupBy: "route_id", Attribution: filter, Limit: 10})
	if err != nil {
		t.Fatalf("LLMBreakdown() error = %v", err)
	}
	if len(breakdown.Items) != 1 || breakdown.Items[0]["group_value"] != "r-owned" {
		t.Fatalf("breakdown = %#v, want a single r-owned group", breakdown.Items)
	}
	if rc := breakdown.Items[0]["request_count"]; rc != int64(1) {
		t.Fatalf("breakdown request_count = %v, want 1", rc)
	}
	series, err := q.LLMTimeseries(usage.TimeseriesOptions{Bucket: "hour", GroupBy: "route_id", Attribution: filter})
	if err != nil {
		t.Fatalf("LLMTimeseries() error = %v", err)
	}
	if len(series.Items) != 1 || series.Items[0]["group_value"] != "r-owned" {
		t.Fatalf("timeseries = %#v, want a single r-owned group", series.Items)
	}
	if rc := series.Items[0]["request_count"]; rc != int64(1) {
		t.Fatalf("timeseries request_count = %v, want 1", rc)
	}
	interactionSeries, err := q.InteractionsTimeseries(usage.TimeseriesOptions{Bucket: "hour", GroupBy: "route_id", Attribution: filter})
	if err != nil {
		t.Fatalf("InteractionsTimeseries() error = %v", err)
	}
	if len(interactionSeries.Items) != 1 || interactionSeries.Items[0]["group_value"] != "r-owned" {
		t.Fatalf("interaction timeseries = %#v, want a single r-owned group", interactionSeries.Items)
	}
	if rc := interactionSeries.Items[0]["request_count"]; rc != int64(1) {
		t.Fatalf("interaction timeseries request_count = %v, want 1", rc)
	}

	// A filter remains meaningful when it names the same dimension as group_by.
	filteredBreakdown, err := q.LLMBreakdown(usage.BreakdownOptions{
		GroupBy: "route_id", Filters: map[string]string{"route_id": "r-owned"}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("LLMBreakdown(group filter) error = %v", err)
	}
	if len(filteredBreakdown.Items) != 1 || filteredBreakdown.Items[0]["group_value"] != "r-owned" {
		t.Fatalf("group-filtered breakdown = %#v, want only r-owned", filteredBreakdown.Items)
	}
	if rc := filteredBreakdown.Items[0]["request_count"]; rc != int64(3) {
		t.Fatalf("group-filtered breakdown request_count = %v, want 3", rc)
	}

	// An empty filter must not silently widen to all rows.
	empty, err := q.ListEvents("llm", usage.EventListOptions{Limit: 10, Attribution: &usage.AttributionFilter{}})
	if err != nil {
		t.Fatalf("ListEvents(empty filter) error = %v", err)
	}
	if len(empty.Items) != 0 {
		t.Fatalf("empty attribution filter matched %d rows, want 0", len(empty.Items))
	}
}

func TestInteractionAggregatesSupportUnifiedFilters(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}
	now := time.Now().UTC()
	// Service filters select MCP rows. Session and run filters select ACP rows.
	if err := InsertACPUsageEvent(db, usage.ACPUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "acp-a", SpanID: "s1", StartedAt: now, FinishedAt: now, RouteID: "acp-route", RouteKind: "acp", Success: true, StatusCode: 200, RunID: "run-1"},
		LauncherID:       "codex", Operation: "turn", SessionID: "sess-1",
	}); err != nil {
		t.Fatalf("insert acp-a: %v", err)
	}
	if err := InsertACPUsageEvent(db, usage.ACPUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "acp-b", SpanID: "s2", StartedAt: now, FinishedAt: now, RouteID: "acp-route", RouteKind: "acp", Success: true, StatusCode: 200, RunID: "run-2"},
		LauncherID:       "codex", Operation: "turn", SessionID: "sess-2",
	}); err != nil {
		t.Fatalf("insert acp-b: %v", err)
	}
	if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "llm-1", SpanID: "s3", StartedAt: now, FinishedAt: now, RouteID: "llm-route", RouteKind: "llm", Success: true, StatusCode: 200},
		LLMAPI:           "openai", ProviderID: "p1",
	}); err != nil {
		t.Fatalf("insert llm-1: %v", err)
	}
	if err := InsertMCPUsageEvent(db, usage.MCPUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "mcp-1", SpanID: "s4", StartedAt: now, FinishedAt: now, RouteKind: "mcp"},
		ServiceID:        "docs",
	}); err != nil {
		t.Fatalf("insert mcp-1: %v", err)
	}

	q := NewUsageQueries(db)

	byService, err := q.InteractionsSummary(usage.BreakdownOptions{GroupBy: "route_kind", Limit: 10, Filters: map[string]string{"service_id": "docs"}})
	if err != nil {
		t.Fatalf("InteractionsSummary(service_id) error = %v", err)
	}
	if len(byService.Items) != 1 || byService.Items[0]["group_value"] != "mcp" {
		t.Fatalf("service_id summary = %#v, want only mcp group", byService.Items)
	}
	if rc := byService.Items[0]["request_count"]; rc != int64(1) {
		t.Fatalf("service_id summary request_count = %v, want 1", rc)
	}

	// session_id narrows to a single ACP session.
	bySession, err := q.InteractionsSummary(usage.BreakdownOptions{GroupBy: "route_kind", Limit: 10, Filters: map[string]string{"session_id": "sess-1"}})
	if err != nil {
		t.Fatalf("InteractionsSummary(session_id) error = %v", err)
	}
	if len(bySession.Items) != 1 || bySession.Items[0]["group_value"] != "acp" {
		t.Fatalf("session_id summary = %#v, want only acp group", bySession.Items)
	}
	if rc := bySession.Items[0]["request_count"]; rc != int64(1) {
		t.Fatalf("session_id summary request_count = %v, want 1", rc)
	}

	for _, tc := range []struct {
		name    string
		filters map[string]string
		kind    string
		want    int64
	}{
		{name: "service", filters: map[string]string{"service_id": "docs"}, kind: "mcp", want: 1},
		{name: "session", filters: map[string]string{"session_id": "sess-1"}, kind: "acp", want: 1},
		{name: "run", filters: map[string]string{"run_id": "run-1"}, kind: "acp", want: 1},
	} {
		t.Run("timeseries_"+tc.name, func(t *testing.T) {
			series, err := q.InteractionsTimeseries(usage.TimeseriesOptions{
				Bucket: "hour", GroupBy: "route_kind", Filters: tc.filters,
			})
			if err != nil {
				t.Fatalf("InteractionsTimeseries() error = %v", err)
			}
			if len(series.Items) != 1 || series.Items[0]["group_value"] != tc.kind {
				t.Fatalf("InteractionsTimeseries() items = %#v, want only %s", series.Items, tc.kind)
			}
			if got := series.Items[0]["request_count"]; got != tc.want {
				t.Fatalf("InteractionsTimeseries() request_count = %v, want %d", got, tc.want)
			}
		})
	}
}

func TestAgentAttributionDoesNotUseHistoricalACPServiceID(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}
	now := time.Now().UTC()
	// A historical, untagged ACP service row is retained but must not become an
	// active Agent identity after the unified route cutover.
	if err := InsertACPUsageEvent(db, usage.ACPUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "acp-svc-only", SpanID: "s1", StartedAt: now, FinishedAt: now, RouteID: "unlisted-route", RouteKind: "acp", Success: true, StatusCode: 200},
		LauncherID:       "codex", Operation: "turn", SessionID: "sess-1",
	}); err != nil {
		t.Fatalf("insert acp: %v", err)
	}
	if err := db.Exec(`ALTER TABLE acp_usage_events ADD COLUMN service_id TEXT`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`UPDATE acp_usage_events SET service_id = 'codex-main' WHERE event_id = 'acp-svc-only'`).Error; err != nil {
		t.Fatal(err)
	}
	if err := MigrateUsageTables(db); err != nil {
		t.Fatal(err)
	}
	// Untagged MCP event whose service_id COLLIDES with the agent's ACP service id
	// (acp_services and connectors are separate stores with no global id
	// uniqueness). The ACP-scoped service arm must never credit it to the agent.
	if err := InsertMCPUsageEvent(db, usage.MCPUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "mcp-collision", SpanID: "s2", StartedAt: now, FinishedAt: now, RouteID: "mcp-route", RouteKind: "mcp", Success: true, StatusCode: 200},
		ServiceID:        "codex-main", Method: "tools/call", ToolName: "lookup",
	}); err != nil {
		t.Fatalf("insert mcp: %v", err)
	}
	if err := InsertACPUsageEvent(db, usage.ACPUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "agent-acp", SpanID: "s3", StartedAt: now, FinishedAt: now, RouteID: "agent-route", RouteKind: "agent", RouteProtocol: "at", Success: true, StatusCode: 200, AgentID: "coding-agent", RunID: "run-1", RuntimeType: "acp"},
		LauncherID:       "codex", Operation: "turn", SessionID: "sess-new",
	}); err != nil {
		t.Fatalf("insert unified acp: %v", err)
	}

	q := NewUsageQueries(db)
	filter := &usage.AttributionFilter{AgentID: "coding-agent"}
	interactions, err := q.ListInteractions(usage.EventListOptions{Limit: 10, Attribution: filter})
	if err != nil {
		t.Fatalf("ListInteractions() error = %v", err)
	}
	got := map[string]bool{}
	for _, item := range interactions.Items {
		got[item["event_id"].(string)] = true
	}
	if got["acp-svc-only"] {
		t.Fatalf("historical service identity leaked into Agent attribution: %#v", got)
	}
	if !got["agent-acp"] || got["mcp-collision"] {
		t.Fatalf("direct Agent attribution = %#v, want only agent-acp", got)
	}
	sessionFiltered, err := q.ListInteractions(usage.EventListOptions{
		Limit:       10,
		Attribution: filter,
		Filters:     map[string]string{"session_id": "sess-new"},
	})
	if err != nil {
		t.Fatalf("ListInteractions(session filter) error = %v", err)
	}
	if len(sessionFiltered.Items) != 1 || sessionFiltered.Items[0]["event_id"] != "agent-acp" || sessionFiltered.Items[0]["session_id"] != "sess-new" {
		t.Fatalf("session-filtered interactions = %#v, want only agent-acp with sess-new", sessionFiltered.Items)
	}

	// The MCP breakdown must likewise ignore the ACP service arm: the collision
	// event is untagged and on no owned route, so it must not appear.
	mcp, err := q.MCPToolsSummary(usage.SummaryOptions{Limit: 10, Attribution: filter})
	if err != nil {
		t.Fatalf("MCPToolsSummary() error = %v", err)
	}
	if len(mcp.Items) != 0 {
		t.Fatalf("mcp summary must not attribute the same-named service collision: %#v", mcp.Items)
	}

	summary, err := q.InteractionsSummary(usage.BreakdownOptions{GroupBy: "route_kind", Limit: 10, Attribution: filter})
	if err != nil {
		t.Fatalf("InteractionsSummary() error = %v", err)
	}
	if len(summary.Items) != 1 || summary.Items[0]["group_value"] != "agent" {
		t.Fatalf("interactions summary = %#v, want unified agent route", summary.Items)
	}
	if rc := summary.Items[0]["request_count"]; rc != int64(1) {
		t.Fatalf("interactions summary request_count = %v, want 1", rc)
	}
}

// fakeAttributor maps a fixed route id to an agent for the observer test.
type fakeAttributor struct{ routeID, agentID string }

func (f fakeAttributor) ResolveAgentID(routeID, _, _ string) (string, bool) {
	if routeID == f.routeID {
		return f.agentID, true
	}
	return "", false
}

func TestObserverStampsMCPAgentIDFromAttribution(t *testing.T) {
	sink := &usage.InMemorySink{}
	attribution := usage.NewAgentAttribution()
	attribution.Set(fakeAttributor{routeID: "r1", agentID: "coding-agent"})
	obs := usage.NewObserverWithAttribution(sink, attribution)
	span, _ := obs.Begin(t.Context(), usage.InteractionDimensions{RouteID: "r1", RouteKind: "mcp"})
	span.Finish(usage.InteractionOutcome{Success: true, StatusCode: 200})
	if len(sink.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(sink.Events))
	}
	ev, ok := sink.Events[0].(usage.MCPUsageEvent)
	if !ok {
		t.Fatalf("event type = %T, want MCPUsageEvent", sink.Events[0])
	}
	if ev.AgentID != "coding-agent" {
		t.Fatalf("AgentID = %q, want coding-agent", ev.AgentID)
	}
}

func TestUsageWriterQuerySummaryAndEvents(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if db == nil {
		t.Fatal("Database() = nil")
	}
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}
	now := time.Now().UTC()
	if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{
		InteractionEvent: usage.InteractionEvent{
			EventID: "ev-1", SpanID: "span-1", StartedAt: now, FinishedAt: now.Add(10 * time.Millisecond),
			RouteID: "route-1", RouteKind: "llm", RouteProtocol: "openai", Success: true, StatusCode: 200, LatencyMS: 10,
		},
		LLMAPI: "openai", ProviderID: "provider-1", UpstreamModel: "gpt-4o", InputTokens: 3, OutputTokens: 4, TotalTokens: 7,
		CachedTokens: 2, ReasoningTokens: 1, UsageFinalized: true,
		RequestToolCount: 2, RequestToolNames: []string{"read_file", "write_file"}, ToolCallCount: 1, ToolNames: []string{"read_file"},
	}); err != nil {
		t.Fatalf("InsertLLMUsageEvent() error = %v", err)
	}
	q := NewUsageQueries(db)
	summary, err := q.Summary()
	if err != nil {
		t.Fatalf("Summary() error = %v", err)
	}
	if summary.LLM.RequestCount != 1 || summary.LLM.TotalTokens != 7 {
		t.Fatalf("summary.LLM = %+v, want one request and 7 tokens", summary.LLM)
	}
	if summary.LLM.CachedTokens != 2 || summary.LLM.ReasoningTokens != 1 {
		t.Fatalf("summary.LLM = %+v, want 2 cached and 1 reasoning tokens", summary.LLM)
	}
	events, err := q.ListEvents("llm", usage.EventListOptions{
		Limit:   10,
		Filters: map[string]string{"provider_id": "provider-1"},
	})
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}
	if len(events.Items) != 1 || events.Items[0]["event_id"] != "ev-1" {
		t.Fatalf("events = %#v, want ev-1", events.Items)
	}
	if events.Items[0]["cached_tokens"] != int64(2) || events.Items[0]["reasoning_tokens"] != int64(1) {
		t.Fatalf("event token details = %#v, want cached_tokens 2 and reasoning_tokens 1", events.Items[0])
	}
	interactions, err := q.ListInteractions(usage.EventListOptions{Limit: 10})
	if err != nil {
		t.Fatalf("ListInteractions() error = %v", err)
	}
	if len(interactions.Items) != 1 || interactions.Items[0]["route_kind"] != "llm" {
		t.Fatalf("interactions = %#v, want llm interaction", interactions.Items)
	}
	if interactions.Items[0]["cached_tokens"] != int64(2) || interactions.Items[0]["reasoning_tokens"] != int64(1) {
		t.Fatalf("interaction token details = %#v, want cached_tokens 2 and reasoning_tokens 1 projected", interactions.Items[0])
	}
	timeseries, err := q.LLMTimeseries(usage.TimeseriesOptions{Bucket: "hour", GroupBy: "provider_id"})
	if err != nil {
		t.Fatalf("LLMTimeseries() error = %v", err)
	}
	if len(timeseries.Items) != 1 || timeseries.Items[0]["group_value"] != "provider-1" {
		t.Fatalf("timeseries = %#v, want provider-1", timeseries.Items)
	}
	breakdown, err := q.LLMBreakdown(usage.BreakdownOptions{GroupBy: "provider_id", OrderBy: "total_tokens", Limit: 10})
	if err != nil {
		t.Fatalf("LLMBreakdown() error = %v", err)
	}
	if len(breakdown.Items) != 1 || breakdown.Items[0]["group_value"] != "provider-1" {
		t.Fatalf("breakdown = %#v, want provider-1", breakdown.Items)
	}
	if err := InsertMCPUsageEvent(db, usage.MCPUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "ev-2", SpanID: "span-2", StartedAt: now, FinishedAt: now, RouteID: "mcp-route", RouteKind: "mcp", RouteProtocol: "mcp", Success: true, StatusCode: 200},
		ServiceID:        "svc-1", Method: "tools/call", ToolName: "lookup",
	}); err != nil {
		t.Fatalf("InsertMCPUsageEvent() error = %v", err)
	}
	toolSummary, err := q.MCPToolsSummary(usage.SummaryOptions{Limit: 10})
	if err != nil {
		t.Fatalf("MCPToolsSummary() error = %v", err)
	}
	if len(toolSummary.Items) != 1 || toolSummary.Items[0]["group_value"] != "lookup" {
		t.Fatalf("tool summary = %#v, want lookup", toolSummary.Items)
	}
	mcpSeries, err := q.MCPTimeseries(usage.TimeseriesOptions{Bucket: "hour", GroupBy: "tool_name"})
	if err != nil {
		t.Fatalf("MCPTimeseries() error = %v", err)
	}
	if len(mcpSeries.Items) != 1 || mcpSeries.Items[0]["group_value"] != "lookup" || mcpSeries.Items[0]["tools_call_count"] != int64(1) {
		t.Fatalf("mcp timeseries = %#v, want lookup with tools_call_count 1", mcpSeries.Items)
	}
	mcpBreakdown, err := q.MCPBreakdown(usage.BreakdownOptions{GroupBy: "method", Limit: 10})
	if err != nil {
		t.Fatalf("MCPBreakdown() error = %v", err)
	}
	if len(mcpBreakdown.Items) != 1 || mcpBreakdown.Items[0]["group_value"] != "tools/call" {
		t.Fatalf("mcp breakdown = %#v, want tools/call", mcpBreakdown.Items)
	}
	if err := InsertACPUsageEvent(db, usage.ACPUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "ev-3", SpanID: "span-3", StartedAt: now, FinishedAt: now, RouteID: "acp-route", RouteKind: "acp", RouteProtocol: "acp", Success: true, StatusCode: 200},
		LauncherID:       "codex", Operation: "turn",
	}); err != nil {
		t.Fatalf("InsertACPUsageEvent() error = %v", err)
	}
	acpSummary, err := q.ACPSummary(usage.BreakdownOptions{GroupBy: "operation", Limit: 10})
	if err != nil {
		t.Fatalf("ACPSummary() error = %v", err)
	}
	if len(acpSummary.Items) != 1 || acpSummary.Items[0]["group_value"] != "turn" {
		t.Fatalf("acp summary = %#v, want turn", acpSummary.Items)
	}
	acpSeries, err := q.ACPTimeseries(usage.TimeseriesOptions{Bucket: "hour", GroupBy: "launcher_id"})
	if err != nil {
		t.Fatalf("ACPTimeseries() error = %v", err)
	}
	if len(acpSeries.Items) != 1 || acpSeries.Items[0]["group_value"] != "codex" || acpSeries.Items[0]["turn_count"] != int64(1) {
		t.Fatalf("acp timeseries = %#v, want codex with turn_count 1", acpSeries.Items)
	}
	acpBreakdown, err := q.ACPBreakdown(usage.BreakdownOptions{GroupBy: "operation", Limit: 10})
	if err != nil {
		t.Fatalf("ACPBreakdown() error = %v", err)
	}
	if len(acpBreakdown.Items) != 1 || acpBreakdown.Items[0]["group_value"] != "turn" {
		t.Fatalf("acp breakdown = %#v, want turn", acpBreakdown.Items)
	}
	interactionSummary, err := q.InteractionsSummary(usage.BreakdownOptions{GroupBy: "route_kind", Limit: 10})
	if err != nil {
		t.Fatalf("InteractionsSummary() error = %v", err)
	}
	if len(interactionSummary.Items) != 3 {
		t.Fatalf("interaction summary count = %d, want 3 groups: %#v", len(interactionSummary.Items), interactionSummary.Items)
	}
	interactionSeries, err := q.InteractionsTimeseries(usage.TimeseriesOptions{Bucket: "hour", GroupBy: "route_kind"})
	if err != nil {
		t.Fatalf("InteractionsTimeseries() error = %v", err)
	}
	if len(interactionSeries.Items) != 3 {
		t.Fatalf("interaction timeseries count = %d, want 3 groups: %#v", len(interactionSeries.Items), interactionSeries.Items)
	}
	// The interactions projection must surface each protocol's labeling column so
	// the consumer can name a span by what it did rather than the route_id.
	mixed, err := q.ListInteractions(usage.EventListOptions{Limit: 10})
	if err != nil {
		t.Fatalf("ListInteractions(mixed) error = %v", err)
	}
	byID := make(map[string]map[string]any, len(mixed.Items))
	for _, item := range mixed.Items {
		id, _ := item["event_id"].(string)
		byID[id] = item
	}
	if got := byID["ev-1"]["upstream_model"]; got != "gpt-4o" {
		t.Fatalf("ev-1 upstream_model = %#v, want gpt-4o", got)
	}
	if got := byID["ev-2"]["tool_name"]; got != "lookup" {
		t.Fatalf("ev-2 tool_name = %#v, want lookup", got)
	}
	if got := byID["ev-3"]["operation"]; got != "turn" {
		t.Fatalf("ev-3 operation = %#v, want turn", got)
	}
	if got := byID["ev-1"]["request_tool_count"]; got != int64(2) {
		t.Fatalf("ev-1 request_tool_count = %#v, want 2", got)
	}
	if got := byID["ev-1"]["request_tool_names"]; got != `["read_file","write_file"]` {
		t.Fatalf("ev-1 request_tool_names = %#v, want read/write tools", got)
	}
	if got := byID["ev-1"]["tool_call_count"]; got != int64(1) {
		t.Fatalf("ev-1 tool_call_count = %#v, want 1", got)
	}
	if got := byID["ev-1"]["tool_names"]; got != `["read_file"]` {
		t.Fatalf("ev-1 tool_names = %#v, want read_file", got)
	}
	if got := byID["ev-1"]["input_tokens"]; got != int64(3) {
		t.Fatalf("ev-1 input_tokens = %#v, want 3", got)
	}
	if got := byID["ev-1"]["output_tokens"]; got != int64(4) {
		t.Fatalf("ev-1 output_tokens = %#v, want 4", got)
	}
	if got := byID["ev-1"]["total_tokens"]; got != int64(7) {
		t.Fatalf("ev-1 total_tokens = %#v, want 7", got)
	}
	// Cross-protocol columns are NULL on branches that do not own them.
	if got := byID["ev-1"]["tool_name"]; got != nil {
		t.Fatalf("ev-1 tool_name = %#v, want nil", got)
	}
	if got := byID["ev-2"]["operation"]; got != nil {
		t.Fatalf("ev-2 operation = %#v, want nil", got)
	}
	if got := byID["ev-2"]["input_tokens"]; got != nil {
		t.Fatalf("ev-2 input_tokens = %#v, want nil", got)
	}
	if got := byID["ev-3"]["tool_call_count"]; got != nil {
		t.Fatalf("ev-3 tool_call_count = %#v, want nil", got)
	}
	old := now.Add(-40 * 24 * time.Hour)
	if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{
		InteractionEvent: usage.InteractionEvent{EventID: "ev-old", SpanID: "span-old", StartedAt: old, FinishedAt: old, RouteID: "old", RouteKind: "llm", RouteProtocol: "openai", Success: true, StatusCode: 200},
		LLMAPI:           "openai", ProviderID: "provider-old",
	}); err != nil {
		t.Fatalf("Insert old LLM event error = %v", err)
	}
	if err := CleanupUsageEvents(db, 30*24*time.Hour); err != nil {
		t.Fatalf("CleanupUsageEvents() error = %v", err)
	}
	var oldCount int64
	if err := db.Raw(`SELECT COUNT(*) FROM llm_usage_events WHERE event_id='ev-old'`).Row().Scan(&oldCount); err != nil {
		t.Fatalf("query old count: %v", err)
	}
	if oldCount != 0 {
		t.Fatalf("old event count = %d, want 0", oldCount)
	}
}

func TestUsageSummaryPreservesFractionalAverageLatency(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}
	now := time.Now().UTC()
	for i, latency := range []int64{10, 11} {
		base := usage.InteractionEvent{
			StartedAt: now, FinishedAt: now.Add(time.Duration(latency) * time.Millisecond),
			Success: true, StatusCode: 200, LatencyMS: latency,
		}
		llmEvent := base
		llmEvent.EventID = "fractional-llm-" + fmt.Sprint(i)
		llmEvent.SpanID = "llm-span-" + fmt.Sprint(i)
		llmEvent.RouteID = "llm-route"
		llmEvent.RouteKind = "llm"
		if err := InsertLLMUsageEvent(db, usage.LLMUsageEvent{
			InteractionEvent: llmEvent,
			UsageFinalized:   true,
		}); err != nil {
			t.Fatalf("InsertLLMUsageEvent(%d) error = %v", i, err)
		}
		mcpEvent := base
		mcpEvent.EventID = "fractional-mcp-" + fmt.Sprint(i)
		mcpEvent.SpanID = "mcp-span-" + fmt.Sprint(i)
		mcpEvent.RouteID = "mcp-route"
		mcpEvent.RouteKind = "mcp"
		if err := InsertMCPUsageEvent(db, usage.MCPUsageEvent{InteractionEvent: mcpEvent, Method: "tools/call"}); err != nil {
			t.Fatalf("InsertMCPUsageEvent(%d) error = %v", i, err)
		}
		acpEvent := base
		acpEvent.EventID = "fractional-acp-" + fmt.Sprint(i)
		acpEvent.SpanID = "acp-span-" + fmt.Sprint(i)
		acpEvent.RouteID = "acp-route"
		acpEvent.RouteKind = "agent"
		if err := InsertACPUsageEvent(db, usage.ACPUsageEvent{InteractionEvent: acpEvent, Operation: "turn"}); err != nil {
			t.Fatalf("InsertACPUsageEvent(%d) error = %v", i, err)
		}
		builtinEvent := base
		builtinEvent.EventID = "fractional-builtin-" + fmt.Sprint(i)
		builtinEvent.SpanID = "builtin-span-" + fmt.Sprint(i)
		builtinEvent.RouteID = "builtin-route"
		builtinEvent.RouteKind = "agent"
		if err := InsertBuiltinUsageEvent(db, usage.BuiltinUsageEvent{InteractionEvent: builtinEvent, Operation: "turn"}); err != nil {
			t.Fatalf("InsertBuiltinUsageEvent(%d) error = %v", i, err)
		}
		a2aEvent := base
		a2aEvent.EventID = "fractional-a2a-" + fmt.Sprint(i)
		a2aEvent.SpanID = "a2a-span-" + fmt.Sprint(i)
		a2aEvent.RouteID = "a2a-route"
		a2aEvent.RouteKind = "agent"
		if err := InsertA2AUsageEvent(db, a2aEvent); err != nil {
			t.Fatalf("InsertA2AUsageEvent(%d) error = %v", i, err)
		}
	}

	summary, err := NewUsageQueries(db).Summary()
	if err != nil {
		t.Fatalf("Summary() error = %v", err)
	}
	for _, tc := range []struct {
		name string
		got  float64
	}{
		{name: "LLM", got: summary.LLM.AvgLatencyMS},
		{name: "MCP", got: summary.MCP.AvgLatencyMS},
		{name: "ACP", got: summary.ACP.AvgLatencyMS},
		{name: "Builtin", got: summary.Builtin.AvgLatencyMS},
		{name: "A2A", got: summary.A2A.AvgLatencyMS},
	} {
		if tc.got != 10.5 {
			t.Errorf("summary.%s.AvgLatencyMS = %v, want 10.5", tc.name, tc.got)
		}
	}
}

func TestInteractionsTimeseriesIncludesBuiltinAndA2ARuntimeTables(t *testing.T) {
	backend, err := configsqlite.Open(t.Context(), configsqlite.Config{SQLitePath: t.TempDir() + "/usage.db"}, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	db := backend.Database()
	if err := MigrateUsageTables(db); err != nil {
		t.Fatalf("MigrateUsageTables() error = %v", err)
	}
	now := time.Now().UTC()
	if err := InsertBuiltinUsageEvent(db, usage.BuiltinUsageEvent{
		InteractionEvent: usage.InteractionEvent{
			EventID: "builtin-turn", SpanID: "builtin-span", StartedAt: now, FinishedAt: now.Add(10 * time.Millisecond),
			RouteID: "agent-route", RouteKind: "agent", RouteProtocol: "at", RuntimeType: "builtin",
			Success: true, StatusCode: 200, LatencyMS: 10,
		},
		Operation: "turn",
	}); err != nil {
		t.Fatalf("InsertBuiltinUsageEvent() error = %v", err)
	}
	if err := InsertA2AUsageEvent(db, usage.InteractionEvent{
		EventID: "http-turn", SpanID: "http-span", StartedAt: now, FinishedAt: now.Add(20 * time.Millisecond),
		RouteID: "agent-route", RouteKind: "agent", RouteProtocol: "a2a", RuntimeType: "http",
		Success: true, StatusCode: 200, LatencyMS: 20,
	}); err != nil {
		t.Fatalf("InsertA2AUsageEvent() error = %v", err)
	}

	series, err := NewUsageQueries(db).InteractionsTimeseries(usage.TimeseriesOptions{
		Bucket: "hour", GroupBy: "runtime_type", Filters: map[string]string{"route_kind": "agent"},
	})
	if err != nil {
		t.Fatalf("InteractionsTimeseries() error = %v", err)
	}
	if len(series.Items) != 2 {
		t.Fatalf("InteractionsTimeseries() items = %#v, want builtin and http", series.Items)
	}
	seen := map[string]bool{}
	for _, item := range series.Items {
		seen[fmt.Sprint(item["group_value"])] = true
	}
	if !seen["builtin"] || !seen["http"] {
		t.Fatalf("InteractionsTimeseries() runtime groups = %#v, want builtin and http", seen)
	}

	summary, err := NewUsageQueries(db).InteractionsSummary(usage.BreakdownOptions{
		GroupBy: "runtime_type", Filters: map[string]string{"runtime_type": "builtin"}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("InteractionsSummary(group filter) error = %v", err)
	}
	if len(summary.Items) != 1 || summary.Items[0]["group_value"] != "builtin" {
		t.Fatalf("InteractionsSummary(group filter) items = %#v, want only builtin", summary.Items)
	}
}
