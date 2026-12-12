package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/configrepair"
	usagesqlite "github.com/agent-guide/agent-gateway/internal/observability/persistence/sqlite"
	"github.com/agent-guide/agent-gateway/internal/strictjson"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/anthropic"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/claudecode"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/codex"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/deepseek"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/gemini"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/grok"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/ollama"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/openai"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/openrouter"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/qwen"
	_ "github.com/agent-guide/agent-gateway/pkg/llm/provider/zhipu"
)

func main() {
	// The wrapper runs the Go toolchain in the module directory.
	if dir := os.Getenv("AGW_CONFIG_REPAIR_CALLER_DIR"); dir != "" {
		if err := os.Chdir(dir); err != nil {
			fmt.Fprintf(os.Stderr, "restore caller's working directory: %v\n", err)
			os.Exit(1)
		}
	}
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("repair-architecture-config", flag.ContinueOnError)
	flags.SetOutput(out)
	dbPath := flags.String("db", "", "existing SQLite file (inspection never starts the gateway)")
	staticPath := flags.String("static-config", "", "static GatewayBundle YAML or adapted Caddy JSON")
	caddy := flags.Bool("caddy-json", false, "static file is adapted Caddy JSON")
	convertConnectors := flags.Bool("convert-connectors", false, "convert legacy MCP services and Agent/route references after stopping services")
	prepareACPUsage := flags.Bool("prepare-acp-usage", false, "archive and prepare legacy ACP usage service IDs after stopping services")
	acpUsageAgents := flags.String("acp-usage-agent-map", "", "JSON object mapping historical ACP usage event IDs to confirmed Agent IDs")
	operations := flags.String("repair", "", "repair operations JSON to apply after stopping services or include in an export")
	export := flags.String("export-repairs", "", "write a validated SQLite repair batch to a new JSON file without applying it")
	allowedModels := make(map[string][]allowedModel)
	flags.Func("allow-model", `explicit model for a legacy direct route in an export (route-id=upstream-model, repeatable, escape '=' in route IDs as '\=')`, func(value string) error {
		route, model, ok := splitAllowedModel(value)
		if !ok {
			return fmt.Errorf(`expected route-id=upstream-model (escape '=' in route IDs as '\=')`)
		}
		allowedModels[route] = append(allowedModels[route], allowedModel{Name: model, UpstreamModel: model})
		return nil
	})
	target := flags.String("target", "db", "repair target: db or static (the other source is read-only)")
	backup := flags.String("backup", "", "unused backup filename, required when applying changes")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	if *dbPath == "" && *staticPath == "" {
		return fmt.Errorf("provide --db and/or --static-config")
	}
	if *target != "db" && *target != "static" {
		return fmt.Errorf("--target must be db or static")
	}
	if *prepareACPUsage {
		if *dbPath == "" || *backup == "" || *target != "db" || *staticPath != "" || *caddy || *operations != "" || *export != "" || *convertConnectors || len(allowedModels) != 0 {
			return fmt.Errorf("--prepare-acp-usage requires --db and an unused --backup path and runs separately from configuration repairs")
		}
		return prepareLegacyACPUsage(ctx, out, *dbPath, *backup, *acpUsageAgents)
	}
	if *acpUsageAgents != "" {
		return fmt.Errorf("--acp-usage-agent-map requires --prepare-acp-usage")
	}
	if *export != "" && (*dbPath == "" || *target != "db") {
		return fmt.Errorf("--export-repairs requires --db and --target db")
	}
	if len(allowedModels) > 0 && *export == "" {
		return fmt.Errorf("--allow-model requires --export-repairs")
	}
	if *convertConnectors && (*dbPath == "" || *target != "db") {
		return fmt.Errorf("--convert-connectors requires --db and --target db")
	}
	var ops []configrepair.Operation
	if *operations != "" {
		if *export == "" {
			if *target == "db" && *dbPath == "" {
				return fmt.Errorf("--db is required for --target db")
			}
			if *target == "static" && *staticPath == "" {
				return fmt.Errorf("--static-config is required for --target static")
			}
		}
		var err error
		ops, err = readOperations(*operations)
		if err != nil {
			return err
		}
	}
	if *export == "" && (len(ops) > 0 || *convertConnectors) && *backup == "" {
		return fmt.Errorf("repairs require an unused --backup path")
	}
	var records []configrepair.Record
	var layoutIssue *configrepair.Issue
	var static []configrepair.Record
	var doc *configrepair.StaticDocument
	var original []byte
	if *staticPath != "" {
		var err error
		original, err = os.ReadFile(*staticPath)
		if err != nil {
			return err
		}
		doc, err = configrepair.DecodeStatic(original, *caddy)
		if err != nil {
			return err
		}
		static, err = doc.Records()
		if err != nil {
			return err
		}
	}
	if *export != "" {
		for _, id := range slices.Sorted(maps.Keys(allowedModels)) {
			data, err := json.Marshal(struct {
				Models []allowedModel `json:"models"`
			}{Models: allowedModels[id]})
			if err != nil {
				return err
			}
			ops = append(ops, configrepair.Operation{Family: "routes", ID: id, Action: "convert-target", Data: data})
		}
		return exportRepairs(ctx, out, *dbPath, *export, static, ops, *convertConnectors)
	}
	if *dbPath != "" {
		writeDB := *target == "db" && (len(ops) > 0 || *convertConnectors)
		db, err := configrepair.OpenSQLite(*dbPath, writeDB)
		if err != nil {
			return err
		}
		defer db.Close()
		if *convertConnectors {
			if err := configrepair.ConvertConnectors(ctx, db, *backup, static, ops...); err != nil {
				return err
			}
			fmt.Fprintln(out, "Connector conversion committed; backup:", *backup)
			return nil
		}
		if writeDB {
			if err := configrepair.RepairSQLite(ctx, db, *backup, static, ops); err != nil {
				return err
			}
			fmt.Fprintln(out, "Repair committed and rechecked; backup:", *backup)
			return nil
		}
		if len(ops) == 0 {
			if err := configrepair.CheckSQLiteLayout(ctx, db); err != nil {
				if !errors.Is(err, configrepair.ErrLegacyConnectorLayout) {
					return err
				}
				layoutIssue = &configrepair.Issue{Family: "mcp_services", Field: "table", Action: err.Error()}
			}
		}
		records, err = configrepair.ReadSQLite(ctx, db)
		if err != nil {
			return err
		}
	}
	if len(ops) == 0 {
		records = append(records, static...)
		issues := configrepair.Inspect(records)
		if layoutIssue != nil {
			issues = append(issues, *layoutIssue)
		}
		if len(issues) == 0 {
			if err := configrepair.Validate(records); err != nil {
				issues = append(issues, configrepair.Issue{Field: "validation", Action: err.Error()})
			}
		}
		if issues == nil {
			issues = []configrepair.Issue{}
		}
		if err := json.NewEncoder(out).Encode(issues); err != nil {
			return err
		}
		if len(issues) > 0 {
			return fmt.Errorf("configuration needs explicit offline repair; see docs/guides/architecture-config-recovery.md")
		}
		return nil
	}
	for _, op := range ops {
		if op.Family == "virtual_keys" {
			return fmt.Errorf("VirtualKey operations require --target db")
		}
		if op.Family == "acp_launchers" {
			return fmt.Errorf("ACP launcher operations require --target db")
		}
	}
	for i := range static {
		static[i].Static = false
	}
	for i := range records {
		records[i].Static = true
	}
	staged, err := configrepair.Apply(append(static, records...), ops)
	if err != nil {
		return err
	}
	if err := configrepair.Validate(staged); err != nil {
		return fmt.Errorf("full recheck: %w", err)
	}
	var repaired []configrepair.Record
	for _, r := range staged {
		if !r.Static {
			repaired = append(repaired, r)
		}
	}
	data, err := doc.Encode(repaired)
	if err != nil {
		return err
	}
	// Reparse the final bytes to validate what the next startup will load.
	check, err := configrepair.DecodeStatic(data, *caddy)
	if err != nil {
		return err
	}
	final, err := check.Records()
	if err != nil {
		return err
	}
	if err := configrepair.Validate(append(final, records...)); err != nil {
		return err
	}
	if err := configrepair.WriteStatic(*staticPath, *backup, original, data); err != nil {
		return err
	}
	fmt.Fprintln(out, "Static repair saved and rechecked; backup:", *backup)
	return nil
}

type allowedModel struct {
	Name          string `json:"name"`
	UpstreamModel string `json:"upstream_model"`
}

// Only the route ID uses escaping. Everything after the separator is the
// literal upstream model name.
func splitAllowedModel(value string) (route, model string, ok bool) {
	for i := 0; i < len(value); i++ {
		if value[i] != '=' || (i > 0 && value[i-1] == '\\') {
			continue
		}
		return strings.ReplaceAll(value[:i], `\=`, "="), value[i+1:], i > 0 && i < len(value)-1
	}
	return "", "", false
}

func exportRepairs(ctx context.Context, out io.Writer, dbPath, outputPath string, static []configrepair.Record, explicit []configrepair.Operation, convertConnectors bool) error {
	db, err := configrepair.OpenSQLite(dbPath, false)
	if err != nil {
		return err
	}
	defer db.Close()
	ops, err := configrepair.GenerateSQLiteRepairs(ctx, db, static, explicit, convertConnectors)
	if err != nil {
		return fmt.Errorf("cannot export a complete repair batch: %w", err)
	}
	if ops == nil {
		ops = []configrepair.Operation{}
	}
	data, err := json.MarshalIndent(ops, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create repair export: %w", err)
	}
	_, writeErr := file.Write(append(data, '\n'))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return errors.Join(err, os.Remove(outputPath))
	}
	fmt.Fprintf(out, "Exported %d validated repair operations to %s\n", len(ops), outputPath)
	if convertConnectors {
		fmt.Fprintln(out, "Include --convert-connectors when applying this batch.")
	}
	return nil
}

func prepareLegacyACPUsage(ctx context.Context, out io.Writer, dbPath, backup, mapPath string) error {
	var eventAgents map[string]string
	if mapPath != "" {
		raw, err := os.ReadFile(mapPath)
		if err != nil {
			return err
		}
		if err := strictjson.Decode(raw, &eventAgents, 4<<20, 4); err != nil || eventAgents == nil {
			return fmt.Errorf("ACP usage Agent map must be a JSON object of event IDs to Agent IDs")
		}
		for eventID, agentID := range eventAgents {
			if strings.TrimSpace(eventID) == "" || strings.TrimSpace(agentID) != agentID || agentID == "" {
				return fmt.Errorf("ACP usage Agent map requires nonempty event and Agent IDs")
			}
		}
	}
	db, err := configrepair.OpenSQLite(dbPath, true)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := configrepair.BackupSQLite(ctx, db, backup); err != nil {
		return err
	}
	count, err := usagesqlite.PrepareLegacyACPUsage(ctx, db, eventAgents)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Archived %d ACP usage service IDs in %s and applied %d confirmed Agent mappings\n", count, backup, len(eventAgents))
	return nil
}

func readOperations(path string) ([]configrepair.Operation, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var ops []configrepair.Operation
	if err := decoder.Decode(&ops); err != nil {
		return nil, err
	}
	if ops == nil {
		return nil, fmt.Errorf("repair batch must be a JSON array")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("unexpected trailing JSON")
	}
	for _, op := range ops {
		switch op.Family {
		case "routes", "agents", "connectors", "mcp_services", "provider_models", "logical_models", "acp_launchers", "virtual_keys":
		default:
			return nil, fmt.Errorf("unknown repair family %q", op.Family)
		}
	}
	return ops, nil
}
