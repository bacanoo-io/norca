// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import "github.com/bacanoo-io/norca/norca/norca/structs/config"

const (
	// AllocMigrateAuto copies directly inside a datacenter and falls back to
	// the relay of the servers; it is the default.
	AllocMigrateAuto = "auto"
	// AllocMigrateDirect copies directly only.
	AllocMigrateDirect = "direct"
	// AllocMigrateRelay copies through the servers only.
	AllocMigrateRelay = "relay"

	// DefaultAllocMigratePort is the default port of the direct copy listener.
	DefaultAllocMigratePort = 4651
)

// AllocMigrateConfig is the internal read-only copy of the client agent's
// alloc_migrate setting.
type AllocMigrateConfig struct {
	// Mode is AllocMigrateAuto, AllocMigrateDirect or AllocMigrateRelay.
	Mode string

	// Port is the port of the direct copy listener.
	Port int
}

// AllocMigrateConfigFromAgent creates the internal copy of the agent's
// setting. It never returns nil: without a block, or for a field that is not
// set, the defaults apply.
func AllocMigrateConfigFromAgent(c *config.AllocMigrateConfig) *AllocMigrateConfig {
	out := &AllocMigrateConfig{
		Mode: AllocMigrateAuto,
		Port: DefaultAllocMigratePort,
	}
	if c == nil {
		return out
	}
	if c.Mode != nil {
		out.Mode = *c.Mode
	}
	if c.Port != nil {
		out.Port = *c.Port
	}
	return out
}
