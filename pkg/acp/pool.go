package acp

import "fmt"

// PoolConfig is host-owned. Zero fields select the built-in defaults.
type PoolConfig struct {
	MaxTotalInstances int `json:"max_total_instances,omitempty"`
}

func (p PoolConfig) WithDefaults() PoolConfig {
	if p.MaxTotalInstances == 0 {
		p.MaxTotalInstances = 32
	}
	return p
}

func (p PoolConfig) Validate() error {
	if p.MaxTotalInstances < 0 {
		return fmt.Errorf("acp.max_total_instances must be non-negative")
	}
	return nil
}
