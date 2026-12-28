// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
)

type AutopilotConfig struct {
	// CleanupDeadServers controls whether to remove dead servers when a new
	// server is added to the Raft peers.
	CleanupDeadServers *bool `hcl:"cleanup_dead_servers"`

	// ServerStabilizationTime is the minimum amount of time a server must be
	// in a stable, healthy state before it can be added to the cluster. Only
	// applicable with Raft protocol version 3 or higher.
	ServerStabilizationTime    *time.Duration
	ServerStabilizationTimeHCL string `hcl:"server_stabilization_time" json:"-"`

	// LastContactThreshold is the limit on the amount of time a server can go
	// without leader contact before being considered unhealthy.
	LastContactThreshold    *time.Duration
	LastContactThresholdHCL string `hcl:"last_contact_threshold" json:"-"`

	// MaxTrailingLogs is the amount of entries in the Raft Log that a server can
	// be behind before being considered unhealthy.
	MaxTrailingLogs *int `hcl:"max_trailing_logs"`

	// MinQuorum sets the minimum number of servers required in a cluster
	// before autopilot can prune dead servers.
	MinQuorum *int `hcl:"min_quorum"`

	// (Enterprise-only) EnableRedundancyZones specifies whether to enable redundancy zones.
	EnableRedundancyZones *bool `hcl:"enable_redundancy_zones"`

	// (Enterprise-only) DisableUpgradeMigration will disable Autopilot's upgrade migration
	// strategy of waiting until enough newer-versioned servers have been added to the
	// cluster before promoting them to voters.
	DisableUpgradeMigration *bool `hcl:"disable_upgrade_migration"`

	// (Enterprise-only) EnableCustomUpgrades specifies whether to enable using custom
	// upgrade versions when performing migrations.
	EnableCustomUpgrades *bool `hcl:"enable_custom_upgrades"`

	// TargetVoters is the number of voters autopilot keeps with standby
	// servers; 0 (the default): standbys are never promoted.
	TargetVoters *int `hcl:"target_voters"`

	// StandbyFailoverAfter is how long a voter must be unhealthy before a
	// standby replaces it.
	StandbyFailoverAfter    *time.Duration
	StandbyFailoverAfterHCL string `hcl:"standby_failover_after" json:"-"`

	// StandbyCooldown is the minimum time between two changes of the voter
	// set made for standbys.
	StandbyCooldown    *time.Duration
	StandbyCooldownHCL string `hcl:"standby_cooldown" json:"-"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// DefaultAutopilotConfig returns the canonical defaults for the Nomad
// `autopilot` configuration.
func DefaultAutopilotConfig() *AutopilotConfig {
	return &AutopilotConfig{
		LastContactThreshold:    pointer.Of(200 * time.Millisecond),
		MaxTrailingLogs:         pointer.Of(250),
		ServerStabilizationTime: pointer.Of(10 * time.Second),
	}
}

func (a *AutopilotConfig) Merge(b *AutopilotConfig) *AutopilotConfig {
	result := a.Copy()

	if b.CleanupDeadServers != nil {
		result.CleanupDeadServers = pointer.Of(*b.CleanupDeadServers)
	}
	result.ServerStabilizationTime = pointer.Merge(a.ServerStabilizationTime, b.ServerStabilizationTime)
	if b.ServerStabilizationTimeHCL != "" {
		result.ServerStabilizationTimeHCL = b.ServerStabilizationTimeHCL
	}
	result.LastContactThreshold = pointer.Merge(a.LastContactThreshold, b.LastContactThreshold)
	if b.LastContactThresholdHCL != "" {
		result.LastContactThresholdHCL = b.LastContactThresholdHCL
	}
	result.MaxTrailingLogs = pointer.Merge(a.MaxTrailingLogs, b.MaxTrailingLogs)
	result.MinQuorum = pointer.Merge(a.MinQuorum, b.MinQuorum)
	if b.EnableRedundancyZones != nil {
		result.EnableRedundancyZones = b.EnableRedundancyZones
	}
	if b.DisableUpgradeMigration != nil {
		result.DisableUpgradeMigration = pointer.Of(*b.DisableUpgradeMigration)
	}
	if b.EnableCustomUpgrades != nil {
		result.EnableCustomUpgrades = b.EnableCustomUpgrades
	}
	result.TargetVoters = pointer.Merge(a.TargetVoters, b.TargetVoters)
	result.StandbyFailoverAfter = pointer.Merge(a.StandbyFailoverAfter, b.StandbyFailoverAfter)
	if b.StandbyFailoverAfterHCL != "" {
		result.StandbyFailoverAfterHCL = b.StandbyFailoverAfterHCL
	}
	result.StandbyCooldown = pointer.Merge(a.StandbyCooldown, b.StandbyCooldown)
	if b.StandbyCooldownHCL != "" {
		result.StandbyCooldownHCL = b.StandbyCooldownHCL
	}

	return result
}

// Copy returns a copy of this Autopilot config.
func (a *AutopilotConfig) Copy() *AutopilotConfig {
	if a == nil {
		return nil
	}

	nc := new(AutopilotConfig)
	*nc = *a

	nc.CleanupDeadServers = pointer.Copy(a.CleanupDeadServers)
	nc.ServerStabilizationTime = pointer.Copy(a.ServerStabilizationTime)
	nc.LastContactThreshold = pointer.Copy(a.LastContactThreshold)
	nc.MaxTrailingLogs = pointer.Copy(a.MaxTrailingLogs)
	nc.MinQuorum = pointer.Copy(a.MinQuorum)
	nc.EnableRedundancyZones = pointer.Copy(a.EnableRedundancyZones)
	nc.DisableUpgradeMigration = pointer.Copy(a.DisableUpgradeMigration)
	nc.EnableCustomUpgrades = pointer.Copy(a.EnableCustomUpgrades)
	nc.TargetVoters = pointer.Copy(a.TargetVoters)
	nc.StandbyFailoverAfter = pointer.Copy(a.StandbyFailoverAfter)
	nc.StandbyCooldown = pointer.Copy(a.StandbyCooldown)

	return nc
}

// Validate checks the values that are set. With a limit of zero or less no
// server would ever be healthy, and none would become a voter.
func (a *AutopilotConfig) Validate() error {
	if a == nil {
		return nil
	}
	if d := a.LastContactThreshold; d != nil && *d <= 0 {
		return fmt.Errorf("autopilot.last_contact_threshold must be positive, not %s; leave it out for the default", *d)
	}
	if n := a.MaxTrailingLogs; n != nil && *n <= 0 {
		return fmt.Errorf("autopilot.max_trailing_logs must be positive, not %d; leave it out for the default", *n)
	}
	for _, v := range []struct {
		name  string
		value *time.Duration
	}{
		{"server_stabilization_time", a.ServerStabilizationTime},
		{"standby_failover_after", a.StandbyFailoverAfter},
		{"standby_cooldown", a.StandbyCooldown},
	} {
		if v.value != nil && *v.value < 0 {
			return fmt.Errorf("autopilot.%s must not be negative, but is %s", v.name, *v.value)
		}
	}
	for _, v := range []struct {
		name  string
		value *int
	}{
		{"min_quorum", a.MinQuorum},
		{"target_voters", a.TargetVoters},
	} {
		if v.value != nil && *v.value < 0 {
			return fmt.Errorf("autopilot.%s must not be negative, but is %d", v.name, *v.value)
		}
	}
	return nil
}
