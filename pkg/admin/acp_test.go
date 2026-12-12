package admin

import (
	"testing"

	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
)

func TestACPRuntimeReportsRecoverableThreadID(t *testing.T) {
	const scope = "agent\x00/work\x00client:abc\x00session\x00model"
	active := acpInFlightViews([]acpsession.InFlightTurn{{Scope: scope}})
	pooled := acpInstanceViews([]acpsession.PooledInstanceInfo{{Scope: scope}})
	if active[0].ThreadID != "client:abc" || pooled[0].ThreadID != active[0].ThreadID || pooled[0].AgentID != "agent" {
		t.Fatalf("runtime identifiers: %+v %+v", active, pooled)
	}
}
