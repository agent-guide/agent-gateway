package configrepair

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/caddyjson"
	"github.com/agent-guide/agent-gateway/internal/configyaml"
	"github.com/agent-guide/agent-gateway/internal/strictjson"
)

// StaticDocument retains unrelated static settings as raw JSON-compatible YAML.
// Inputs are bundle YAML or adapted Caddy JSON; no gateway is provisioned.
type StaticDocument struct {
	root  map[string]any
	app   map[string]any
	caddy bool
}

type staticFamily struct{ bundleKey, caddyKey, family, kind string }

func (f staticFamily) key(caddy bool) string {
	if caddy {
		return f.caddyKey
	}
	return f.bundleKey
}

// The Caddy providers map is handled separately from the array families.
var staticFamilies = []staticFamily{
	{"llmRoutes", "llm_routes", "routes", "llm"},
	{"mcpRoutes", "", "routes", "mcp"},
	{"agentRoutes", "", "routes", "agent"},
	{"agents", "", "agents", ""},
	{"providers", "", "providers", ""},
	{"connectors", "", "connectors", ""},
	{"virtualKeys", "", "virtual_keys", ""},
	{"providerModels", "provider_models", "provider_models", ""},
	{"logicalModels", "logical_models", "logical_models", ""},
	{"extensions", "", "extensions", ""},
	{"acpLaunchers", "", "acp_launchers", ""},
}

func DecodeStatic(data []byte, caddy bool) (*StaticDocument, error) {
	d := &StaticDocument{caddy: caddy}
	var raw any
	var err error
	if caddy {
		// YAML can interpret valid JSON numbers outside float64 as strings.
		raw, err = strictjson.Parse(data, len(data), 256)
	} else {
		raw, err = configyaml.Decode(data)
	}
	if err != nil {
		return nil, err
	}
	d.root, _ = raw.(map[string]any)
	if d.root == nil {
		return nil, fmt.Errorf("static config must be an object")
	}
	if caddy {
		if err := strictjson.CheckUniqueFields(d.root); err != nil {
			return nil, fmt.Errorf("static configuration: %w", err)
		}
		canonicalFields(d.root, "apps")
		apps, _ := d.root["apps"].(map[string]any)
		d.app, _ = apps["agent_gateway"].(map[string]any)
		if d.app == nil {
			return nil, fmt.Errorf("expected apps.agent_gateway in adapted Caddy JSON")
		}
	} else {
		d.app = d.root
	}
	if err := strictjson.CheckUniqueFields(d.app); err != nil {
		return nil, fmt.Errorf("static configuration: %w", err)
	}
	if caddy {
		canonicalFields(d.app, "acp", "providers")
		if value, ok := d.app["acp"]; ok {
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			var pool caddyjson.ACPPool
			if err := json.Unmarshal(raw, &pool); err != nil {
				return nil, fmt.Errorf("apps.agent_gateway.acp: %w", err)
			}
		}
	} else {
		canonicalFields(d.app, "kind", "apiVersion")
		if d.root["kind"] != "GatewayBundle" || d.root["apiVersion"] != "gateway.agw/v1alpha1" {
			return nil, fmt.Errorf("expected gateway.agw/v1alpha1 GatewayBundle")
		}
	}
	for _, f := range staticFamilies {
		if key := f.key(caddy); key != "" {
			canonicalFields(d.app, key)
		}
	}
	if !caddy {
		// Records only projects known families into validation. Never report
		// a clean Bundle while retaining an unsupported field on disk.
		for key := range d.app {
			if key == "apiVersion" || key == "kind" {
				continue
			}
			if !slices.ContainsFunc(staticFamilies, func(f staticFamily) bool { return f.bundleKey == key }) {
				return nil, fmt.Errorf("unsupported GatewayBundle field %q", key)
			}
		}
	}
	return d, nil
}

func (d *StaticDocument) Records() ([]Record, error) {
	var out []Record
	add := func(family string, value any, kind string) error {
		if err := strictjson.CheckUniqueFields(value); err != nil {
			return fmt.Errorf("static %s: %w", family, err)
		}
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		obj, err := object(data)
		if err != nil {
			return err
		}
		if kind != "" {
			canonicalFields(obj, "kind", "protocol", "connector_id", "agent_id", "target_policy")
			if _, ok := obj["kind"]; !ok {
				obj["kind"], _ = json.Marshal(kind)
			}
			// Bundle MCP routes default the protocol in their typed decoder.
			// Retain that default in the raw envelope used by offline checks.
			if kind == "mcp" {
				var protocol string
				raw, exists := obj["protocol"]
				if !exists || (json.Unmarshal(raw, &protocol) == nil && strings.TrimSpace(protocol) == "") {
					obj["protocol"], _ = json.Marshal("mcp")
				}
			}
			if kind == "mcp" || kind == "agent" {
				field := "connector_id"
				if kind == "agent" {
					field = "agent_id"
				}
				if id, ok := obj[field]; ok {
					obj["target_policy"], _ = json.Marshal(map[string]json.RawMessage{field: id})
					delete(obj, field)
				}
			}
		}
		fields := []string{"id"}
		if family == "provider_models" {
			fields = []string{"provider_id", "upstream_model"}
			// The stored model decoder checks this required key by exact name.
			canonicalFields(obj, "enabled")
		} else if family == "extensions" {
			fields = []string{"module_id"}
		}
		canonicalFields(obj, fields...)
		values := make([]string, len(fields))
		for i, field := range fields {
			if err := json.Unmarshal(obj[field], &values[i]); err != nil || values[i] == "" {
				return fmt.Errorf("static %s requires explicit IDs for offline repair", family)
			}
		}
		data, _ = json.Marshal(obj)
		out = append(out, Record{Family: family, ID: recordKey(values), Data: data, Static: true, StaticInput: true})
		return nil
	}
	if d.caddy {
		providers, ok := d.app["providers"].(map[string]any)
		if !ok && d.app["providers"] != nil {
			return nil, fmt.Errorf("static Caddy providers must be an object")
		}
		for id, value := range providers {
			obj, ok := value.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid static provider %q", id)
			}
			if err := strictjson.CheckUniqueFields(obj); err != nil {
				return nil, fmt.Errorf("static provider %q: %w", id, err)
			}
			clone := map[string]any{}
			for k, v := range obj {
				clone[k] = v
			}
			canonicalFields(clone, "id")
			// Match Caddy's string decoding and provider.NormalizeConfig.
			// Only an omitted, null or empty ID inherits the registration name.
			existing, ok := clone["id"].(string)
			if !ok && clone["id"] != nil {
				return nil, fmt.Errorf("static provider %q config id must be a string", id)
			}
			if existing == "" {
				clone["id"] = id
			} else if existing != id {
				return nil, fmt.Errorf("static provider %q config id %q must match registration id", id, existing)
			}
			if err := add("providers", clone, ""); err != nil {
				return nil, err
			}
		}
	}
	for _, f := range staticFamilies {
		key := f.key(d.caddy)
		if key == "" {
			continue
		}
		value, exists := d.app[key]
		if !exists {
			continue
		}
		items, ok := value.([]any)
		if !ok {
			return nil, fmt.Errorf("static %s must be an array", key)
		}
		for _, item := range items {
			if err := add(f.family, item, f.kind); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func staticRepairable(family string) bool {
	switch family {
	case "routes", "agents", "provider_models", "logical_models":
		return true
	}
	return false
}

func (d *StaticDocument) Encode(records []Record) ([]byte, error) {
	// Only repairable arrays are rewritten. Including the empty arrays
	// makes deletion of the last record visible in the saved document.
	groups := map[string][]any{}
	for _, f := range staticFamilies {
		key := f.key(d.caddy)
		if key == "" || !staticRepairable(f.family) {
			continue
		}
		if _, exists := d.app[key]; exists {
			groups[key] = []any{}
		}
	}
	for _, r := range records {
		if !staticRepairable(r.Family) {
			continue
		}
		obj, err := object(r.Data)
		if err != nil {
			return nil, err
		}
		var kind string
		if r.Family == "routes" {
			_ = json.Unmarshal(obj["kind"], &kind)
			if kind == "" {
				return nil, fmt.Errorf("missing route kind")
			}
			if kind != "llm" {
				target, err := object(obj["target_policy"])
				if err != nil {
					return nil, err
				}
				field := "connector_id"
				if kind == "agent" {
					field = "agent_id"
				}
				obj[field] = target[field]
				delete(obj, "target_policy")
			}
		}
		var key string
		for _, f := range staticFamilies {
			if f.family == r.Family && f.kind == kind {
				key = f.key(d.caddy)
				break
			}
		}
		if key == "" {
			return nil, fmt.Errorf("unsupported static resource %q with kind %q", r.Family, kind)
		}
		groups[key] = append(groups[key], obj)
	}
	for key, items := range groups {
		d.app[key] = items
	}
	if d.caddy {
		return json.MarshalIndent(d.root, "", "  ")
	}
	return configyaml.Encode(d.root, nil)
}

// WriteStatic saves an exclusive private backup, then atomically replaces the
// static file in its own directory. The database is never mutated here.
func WriteStatic(path, backup string, original, repaired []byte) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("static repair requires a regular file, not a symlink")
	}
	file, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(original); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-repair-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(repaired); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), info.Mode().Perm()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
