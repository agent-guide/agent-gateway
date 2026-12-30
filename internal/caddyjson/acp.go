// Package caddyjson shares Caddy wire formats between the host and offline
// inspection without registering gateway modules or provisioning an app.
package caddyjson

import (
	"time"

	"github.com/agent-guide/agent-gateway/internal/strictjson"
	"github.com/agent-guide/agent-gateway/pkg/acp"
	"github.com/caddyserver/caddy/v2"
)

// ACPPool accepts Caddy duration strings and integer nanoseconds.
type ACPPool acp.PoolConfig

func (p *ACPPool) UnmarshalJSON(data []byte) error {
	var wire struct {
		acp.PoolConfig
		DefaultIdleTTL caddy.Duration `json:"default_idle_ttl"`
	}
	if err := strictjson.DecodeStruct(data, &wire, 64<<20, 256); err != nil {
		return err
	}
	cfg := wire.PoolConfig
	cfg.DefaultIdleTTL = time.Duration(wire.DefaultIdleTTL)
	if err := cfg.Validate(); err != nil {
		return err
	}
	*p = ACPPool(cfg)
	return nil
}
