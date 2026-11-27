package configrepair

import (
	"encoding/json"
	"strings"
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
