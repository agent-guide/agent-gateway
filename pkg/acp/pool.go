package acp

import (
	"fmt"
	"time"
)

// PoolConfig is host-owned. Zero fields select the built-in defaults.
// Per-Agent overrides are resolved before fingerprinting a runtime snapshot.
type PoolConfig struct {
	DefaultIdleTTL      time.Duration `json:"default_idle_ttl,omitempty"`
	DefaultMaxInstances int           `json:"default_max_instances,omitempty"`
	MaxTotalInstances   int           `json:"max_total_instances,omitempty"`
}

func (p PoolConfig) WithDefaults() PoolConfig {
	if p.DefaultIdleTTL == 0 {
		p.DefaultIdleTTL = time.Minute
	}
	if p.DefaultMaxInstances == 0 {
		p.DefaultMaxInstances = 12
	}
	if p.MaxTotalInstances == 0 {
		p.MaxTotalInstances = 32
	}
	return p
}

func (p PoolConfig) Validate() error {
	switch {
	case p.DefaultIdleTTL < 0:
		return fmt.Errorf("acp.default_idle_ttl must be non-negative")
	case p.DefaultMaxInstances < 0:
		return fmt.Errorf("acp.default_max_instances must be non-negative")
	case p.MaxTotalInstances < 0:
		return fmt.Errorf("acp.max_total_instances must be non-negative")
	}
	return nil
}
