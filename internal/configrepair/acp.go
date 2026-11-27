package configrepair

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	acplauncher "github.com/agent-guide/agent-gateway/pkg/acp/launcher"
)

func rawACP(agent map[string]json.RawMessage) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
	runtime, err := object(agent["runtime"])
	if err != nil {
		return nil, nil, err
	}
	var kind string
	if err := json.Unmarshal(runtime["type"], &kind); err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(kind) != "acp" {
		return runtime, nil, nil
	}
	acp, err := object(runtime["acp"])
	return runtime, acp, err
}

func acpLauncherReference(acp map[string]json.RawMessage) string {
	var name string
	_ = json.Unmarshal(acp["launcher"], &name)
	return strings.TrimSpace(name)
}

func hasLegacyACPFields(acp map[string]json.RawMessage) bool {
	return acp["agent_type"] != nil || acp["codex"] != nil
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
		obj, _ := object(r.Data)
		_, acp, _ := rawACP(obj)
		if name := acpLauncherReference(acp); removed[name] {
			conflicts = append(conflicts, fmt.Errorf("agents/%s still references ACP launcher override %q; update the Agent reference before deleting the override", r.ID, name))
		}
	}
	return errors.Join(conflicts...)
}
