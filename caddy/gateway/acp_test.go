package gateway

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/acp"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
)

func TestACPPoolCaddyfileAndJSON(t *testing.T) {
	v, err := parseApp(caddyfile.NewTestDispenser(`agent_gateway {
		acp {
			default_idle_ttl 1m30s
			default_max_instances 3
			max_total_instances 10
		}
		credential_refresh_command refresh
	}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := acp.PoolConfig{DefaultIdleTTL: 90 * time.Second, DefaultMaxInstances: 3, MaxTotalInstances: 10}
	for _, src := range [][]byte{
		v.(httpcaddyfile.App).Value,
		[]byte(`{"acp":{"default_idle_ttl":"90s","default_max_instances":3,"max_total_instances":10},"credential_refresh_command":"refresh"}`),
	} {
		var app App
		if err := json.Unmarshal(src, &app); err != nil || app.ACP != want || app.CredentialRefreshCommand != "refresh" {
			t.Fatalf("got %+v, err=%v, source=%s", app.ACP, err, src)
		}
	}
}

func TestRejectInvalidACPPool(t *testing.T) {
	for _, value := range []string{
		"default_idle_ttl -2s",
		"default_idle_ttl 60",
		"default_idle_ttl 999999999999h",
		"max_total_instances -1",
		"default_max_instances -1",
		"max_total_instances 2 4",
		"max_total_instances 2\nmax_total_instances 3",
		"unsupported 1",
		"default_idle_ttl 2s {\n max_total_instances 2\n}",
		"default_idle_ttl 2s\n}\nacp {\nmax_total_instances 2",
	} {
		if _, err := parseApp(caddyfile.NewTestDispenser("agent_gateway {\nacp {\n"+value+"\n}\n}"), nil); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	for _, value := range []string{
		`{"default_idle_ttl":-1}`,
		`{"default_max_instances":-1}`,
		`{"max_total_instances":-1}`,
		`{"other":0}`,
		`{"max_total_instances":1,"max_total_instances":2}`,
	} {
		if err := json.Unmarshal([]byte(`{"acp":`+value+`}`), &App{}); err == nil {
			t.Errorf("accepted %s", value)
		}
	}
}

func TestACPPoolCannotBeOverwrittenByRepeatedConfiguration(t *testing.T) {
	for _, raw := range []string{
		`{"acp":{"max_total_instances":1},"ACP":{"max_total_instances":10}}`,
		`{"acp":{"max_total_instances":1,"MAX_TOTAL_INSTANCES":10}}`,
		`{"acp":{"default_idle_ttl":"-5s","Default_Idle_TTL":"10s"}}`,
	} {
		if err := json.Unmarshal([]byte(raw), &App{}); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	first, err := parseApp(caddyfile.NewTestDispenser("agent_gateway {\nacp {\nmax_total_instances 1\n}\n}"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseApp(caddyfile.NewTestDispenser("agent_gateway {\ncredential_refresh_command refresh\n}"), first); err == nil {
		t.Error("second agent_gateway block silently discarded ACP pool limits")
	}
}
