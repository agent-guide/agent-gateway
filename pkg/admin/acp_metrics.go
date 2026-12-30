package admin

import (
	"fmt"
	"strings"
)

// Pool sizes are gauges. Use no per-Agent or per-thread labels.
func (h *Handler) acpPrometheus() string {
	if h.acpRuntimeManager == nil {
		return ""
	}
	s := h.acpRuntimeManager.PoolStats()
	var out strings.Builder
	write := func(name, kind, help string, value uint64) {
		name = "agentgateway_acp_" + name
		fmt.Fprintf(&out, "# HELP %s %s\n# TYPE %s %s\n%s %d\n", name, help, name, kind, name, value)
	}
	write("instances", "gauge", "ACP process slots in use.", uint64(s.Total()))
	write("instances_active", "gauge", "Pooled ACP processes with active requests.", uint64(s.Active))
	write("instances_idle", "gauge", "Idle pooled ACP processes.", uint64(s.Idle))
	write("instances_starting", "gauge", "Reserved ACP process starts.", uint64(s.Starting))
	write("instances_reading", "gauge", "Transient ACP reader slots.", uint64(s.Readers))
	write("instances_closing", "gauge", "Detached ACP slots awaiting cleanup.", uint64(s.Closing))
	write("max_total_instances", "gauge", "Gateway ACP process limit.", uint64(s.Limit))
	write("capacity_rejections_total", "counter", "ACP capacity rejections.", s.Rejections)
	write("initialize_failures_total", "counter", "Failed ACP initialize exchanges.", s.InitializeFailures)
	return out.String()
}
