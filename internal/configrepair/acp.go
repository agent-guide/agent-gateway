package configrepair

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/strictjson"
	acplauncher "github.com/agent-guide/agent-gateway/pkg/acp/launcher"
)

// Read the discriminator independently of malformed resources or tools.
type rawRuntime struct {
	Type string
	ACP  map[string]json.RawMessage
}

func readRuntime(obj map[string]json.RawMessage) (rawRuntime, error) {
	var r rawRuntime
	if value := obj["runtime"]; value != nil {
		if err := json.Unmarshal(value, &r); err != nil {
			return r, err
		}
	}
	r.Type = strings.TrimSpace(r.Type)
	canonicalFields(r.ACP, "launcher", "args", "agent_type", "codex", "default_model")
	return r, nil
}

func acpLauncherReference(acp map[string]json.RawMessage) string {
	var name string
	_ = json.Unmarshal(acp["launcher"], &name)
	return strings.TrimSpace(name)
}

func hasLegacyACPFields(acp map[string]json.RawMessage) bool {
	return acp["agent_type"] != nil || acp["codex"] != nil
}

func inspectACPSettings(acp map[string]json.RawMessage, launchers acplauncher.Launchers, add func(string, string)) {
	for field, value := range acp {
		if !strings.EqualFold(field, "idle_ttl") && !strings.EqualFold(field, "max_instances") {
			continue
		}
		var n int64
		if json.Unmarshal(value, &n) != nil || n < 0 {
			add("runtime.acp."+field, "replace the Agent with a non-negative ACP pool setting")
		}
	}
	if hasLegacyACPFields(acp) {
		add("runtime.acp", "use --export-repairs for legacy built-in defaults or explicitly replace the Agent ACP configuration")
		return
	}
	name := acpLauncherReference(acp)
	if name == "" {
		add("runtime.acp.launcher", "replace with a registered ACP launcher name")
	} else if _, known := launchers[name]; !known {
		add("runtime.acp.launcher", fmt.Sprintf("register ACP launcher %q with agwctl apply or in an explicit SQLite repair batch", name))
	}
}

// migrateBuiltinACP converts legacy built-in settings with a direct equivalent.
func migrateBuiltinACP(obj map[string]json.RawMessage) (json.RawMessage, error) {
	runtime, err := readRuntime(obj)
	if err != nil {
		return nil, fmt.Errorf("invalid Agent runtime; explicitly replace the Agent")
	}
	acp := runtime.ACP
	if runtime.Type != "acp" || !hasLegacyACPFields(acp) {
		return nil, nil
	}
	if acp["launcher"] != nil || acp["args"] != nil {
		return nil, fmt.Errorf("legacy ACP fields conflict with launcher or args; explicitly replace the Agent")
	}
	var name string
	if err := json.Unmarshal(acp["agent_type"], &name); err != nil {
		return nil, fmt.Errorf("invalid legacy ACP agent_type; explicitly replace the Agent")
	}
	name = strings.TrimSpace(name)
	builtin, known := acplauncher.DefaultLaunchers()[name]
	if !known {
		return nil, fmt.Errorf("unknown legacy ACP agent_type; explicitly replace the Agent")
	}
	if value := acp["codex"]; value != nil && !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		var settings struct {
			Mode           string   `json:"mode"`
			AdapterCommand string   `json:"adapter_command"`
			AdapterArgs    []string `json:"adapter_args"`
		}
		if name != "codex" || strictjson.DecodeStruct(value, &settings, 4<<20, 16) != nil {
			return nil, fmt.Errorf("legacy ACP options require an explicit Agent replacement")
		}
		if mode := strings.TrimSpace(settings.Mode); mode != "" && mode != "adapter" {
			return nil, fmt.Errorf("legacy Codex mode requires an explicit Agent replacement")
		}
		if command := strings.TrimSpace(settings.AdapterCommand); command != "" && command != builtin.Command {
			return nil, fmt.Errorf("legacy ACP executable requires explicit Agent replacement and launcher selection")
		}
		if len(settings.AdapterArgs) > 0 {
			acp["args"], _ = json.Marshal(settings.AdapterArgs)
		}
	}
	if value := acp["default_model"]; name == "codex" && value != nil {
		var model string
		if err := json.Unmarshal(value, &model); err != nil {
			return nil, fmt.Errorf("invalid legacy ACP default_model; explicitly replace the Agent")
		}
		// The legacy Codex gateway adapter left model selection to codex-acp.
		// Carrying this field forward would enable an ACP option the adapter
		// may not advertise and could make every fresh session fail.
		delete(acp, "default_model")
	}
	delete(acp, "agent_type")
	delete(acp, "codex")
	acp["launcher"], _ = json.Marshal(name)
	// Preserve unrelated runtime fields when writing back the migrated ACP block.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(obj["runtime"], &fields); err != nil {
		return nil, err
	}
	canonicalFields(fields, "acp")
	fields["acp"], _ = json.Marshal(acp)
	obj["runtime"], _ = json.Marshal(fields)
	return json.Marshal(obj)
}

// A removed override leaves a valid built-in name. Require an explicit Agent
// decision before the remaining reference can resolve to that built-in.
func validateACPLauncherRemovals(records []Record, operations []Operation) error {
	removed := map[string]bool{}
	resolved := map[string]bool{}
	for _, op := range operations {
		switch {
		case op.Family == "acp_launchers" && op.Action == "delete" && acplauncher.IsBuiltin(op.ID):
			removed[op.ID] = true
		case op.Family == "agents" && (op.Action == "replace" || op.Action == "delete"):
			resolved[op.ID] = true
		}
	}
	if len(removed) == 0 {
		return nil
	}
	var conflicts []error
	for _, r := range records {
		if r.Family != "agents" || (!r.Static && !r.StaticInput && resolved[r.ID]) {
			continue
		}
		obj, _ := recordObject(r.Family, r.Data)
		runtime, err := readRuntime(obj)
		if err != nil || runtime.Type != "acp" {
			continue // Inspection rejects malformed records.
		}
		acp := runtime.ACP
		name := acpLauncherReference(acp)
		if name == "" {
			_ = json.Unmarshal(acp["agent_type"], &name)
			name = strings.TrimSpace(name)
		}
		if removed[name] {
			conflicts = append(conflicts, fmt.Errorf("agents/%s still references ACP launcher override %q; update the Agent reference before deleting the override", r.ID, name))
		}
	}
	return errors.Join(conflicts...)
}
