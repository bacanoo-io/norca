// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// The scheduler and the autopilot configuration of a region in a release.
// Each exists once in a region and always: a release owns a part of it, the
// fields it sets (Fields), by their names in the files of Rigger
// (scheduler_algorithm, preemption_config.batch_scheduler_enabled,
// last_contact_threshold, ...). The release writes those fields only, over
// the live configuration, and compares only them; the others keep the
// values they have, and a release that no longer has the configuration
// leaves its values as they are.

// ReleaseOperatorConfigName is the name of the scheduler and of the
// autopilot configuration in a release: each exists once in a region, so
// its reference has this fixed name.
const ReleaseOperatorConfigName = "region"

// ReleaseSchedulerConfig is the part of the scheduler configuration of the
// region that a release owns.
type ReleaseSchedulerConfig struct {
	// Fields are the fields the release sets, by their names in the files
	// of Rigger, sorted.
	Fields []string

	// Config holds the values of Fields; its other fields are not the
	// release's.
	Config *SchedulerConfiguration
}

// ReleaseAutopilotConfig is the part of the autopilot configuration of the
// region that a release owns.
type ReleaseAutopilotConfig struct {
	// Fields are the fields the release sets, by their names in the files
	// of Rigger, sorted.
	Fields []string

	// Config holds the values of Fields; its other fields are not the
	// release's.
	Config *AutopilotConfig
}

// schedulerConfigFields are the fields of the scheduler configuration a
// release can own: how to read one and how to copy it.
var schedulerConfigFields = map[string]struct {
	get func(*SchedulerConfiguration) any
	set func(dst, src *SchedulerConfiguration)
}{
	"scheduler_algorithm": {
		func(c *SchedulerConfiguration) any { return c.SchedulerAlgorithm },
		func(d, s *SchedulerConfiguration) { d.SchedulerAlgorithm = s.SchedulerAlgorithm },
	},
	"memory_oversubscription_enabled": {
		func(c *SchedulerConfiguration) any { return c.MemoryOversubscriptionEnabled },
		func(d, s *SchedulerConfiguration) { d.MemoryOversubscriptionEnabled = s.MemoryOversubscriptionEnabled },
	},
	"reject_job_registration": {
		func(c *SchedulerConfiguration) any { return c.RejectJobRegistration },
		func(d, s *SchedulerConfiguration) { d.RejectJobRegistration = s.RejectJobRegistration },
	},
	"pause_eval_broker": {
		func(c *SchedulerConfiguration) any { return c.PauseEvalBroker },
		func(d, s *SchedulerConfiguration) { d.PauseEvalBroker = s.PauseEvalBroker },
	},
	"preemption_config.system_scheduler_enabled": {
		func(c *SchedulerConfiguration) any { return c.PreemptionConfig.SystemSchedulerEnabled },
		func(d, s *SchedulerConfiguration) {
			d.PreemptionConfig.SystemSchedulerEnabled = s.PreemptionConfig.SystemSchedulerEnabled
		},
	},
	"preemption_config.sysbatch_scheduler_enabled": {
		func(c *SchedulerConfiguration) any { return c.PreemptionConfig.SysBatchSchedulerEnabled },
		func(d, s *SchedulerConfiguration) {
			d.PreemptionConfig.SysBatchSchedulerEnabled = s.PreemptionConfig.SysBatchSchedulerEnabled
		},
	},
	"preemption_config.batch_scheduler_enabled": {
		func(c *SchedulerConfiguration) any { return c.PreemptionConfig.BatchSchedulerEnabled },
		func(d, s *SchedulerConfiguration) {
			d.PreemptionConfig.BatchSchedulerEnabled = s.PreemptionConfig.BatchSchedulerEnabled
		},
	},
	"preemption_config.service_scheduler_enabled": {
		func(c *SchedulerConfiguration) any { return c.PreemptionConfig.ServiceSchedulerEnabled },
		func(d, s *SchedulerConfiguration) {
			d.PreemptionConfig.ServiceSchedulerEnabled = s.PreemptionConfig.ServiceSchedulerEnabled
		},
	},
}

// autopilotConfigFields are the fields of the autopilot configuration a
// release can own. The options the autopilot of this build does not
// support are among them: the operator endpoint refuses them when they are
// set, and so does a release (validateAutopilotSupported).
var autopilotConfigFields = map[string]struct {
	get func(*AutopilotConfig) any
	set func(dst, src *AutopilotConfig)
}{
	"cleanup_dead_servers": {
		func(c *AutopilotConfig) any { return c.CleanupDeadServers },
		func(d, s *AutopilotConfig) { d.CleanupDeadServers = s.CleanupDeadServers },
	},
	"last_contact_threshold": {
		func(c *AutopilotConfig) any { return c.LastContactThreshold },
		func(d, s *AutopilotConfig) { d.LastContactThreshold = s.LastContactThreshold },
	},
	"server_stabilization_time": {
		func(c *AutopilotConfig) any { return c.ServerStabilizationTime },
		func(d, s *AutopilotConfig) { d.ServerStabilizationTime = s.ServerStabilizationTime },
	},
	"max_trailing_logs": {
		func(c *AutopilotConfig) any { return c.MaxTrailingLogs },
		func(d, s *AutopilotConfig) { d.MaxTrailingLogs = s.MaxTrailingLogs },
	},
	"min_quorum": {
		func(c *AutopilotConfig) any { return c.MinQuorum },
		func(d, s *AutopilotConfig) { d.MinQuorum = s.MinQuorum },
	},
	"enable_redundancy_zones": {
		func(c *AutopilotConfig) any { return c.EnableRedundancyZones },
		func(d, s *AutopilotConfig) { d.EnableRedundancyZones = s.EnableRedundancyZones },
	},
	"disable_upgrade_migration": {
		func(c *AutopilotConfig) any { return c.DisableUpgradeMigration },
		func(d, s *AutopilotConfig) { d.DisableUpgradeMigration = s.DisableUpgradeMigration },
	},
	"enable_custom_upgrades": {
		func(c *AutopilotConfig) any { return c.EnableCustomUpgrades },
		func(d, s *AutopilotConfig) { d.EnableCustomUpgrades = s.EnableCustomUpgrades },
	},
	"target_voters": {
		func(c *AutopilotConfig) any { return c.TargetVoters },
		func(d, s *AutopilotConfig) { d.TargetVoters = s.TargetVoters },
	},
	"standby_failover_after": {
		func(c *AutopilotConfig) any { return c.StandbyFailoverAfter },
		func(d, s *AutopilotConfig) { d.StandbyFailoverAfter = s.StandbyFailoverAfter },
	},
	"standby_cooldown": {
		func(c *AutopilotConfig) any { return c.StandbyCooldown },
		func(d, s *AutopilotConfig) { d.StandbyCooldown = s.StandbyCooldown },
	},
}

// ReleaseSchedulerConfigFields returns the names of the fields of the
// scheduler configuration a release can own, sorted.
func ReleaseSchedulerConfigFields() []string {
	return slices.Sorted(maps.Keys(schedulerConfigFields))
}

// ReleaseAutopilotConfigFields returns the names of the fields of the
// autopilot configuration a release can own, sorted.
func ReleaseAutopilotConfigFields() []string {
	return slices.Sorted(maps.Keys(autopilotConfigFields))
}

// validateOperatorFields checks the fields of an operator configuration of
// a release: at least one, each known (in known) and named once.
func validateOperatorFields(what string, fields []string, known func(string) bool) error {
	if len(fields) == 0 {
		return fmt.Errorf("the %s of a release sets no field", what)
	}
	var unknown []string
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		switch {
		case seen[f]:
			return fmt.Errorf("the %s of a release names the field %q twice", what, f)
		case !known(f):
			unknown = append(unknown, fmt.Sprintf("%q", f))
		}
		seen[f] = true
	}
	if len(unknown) > 0 {
		return fmt.Errorf("the %s has no field %s", what, strings.Join(unknown, ", "))
	}
	return nil
}

// Validate checks the payload of a scheduler configuration of a release.
func (c *ReleaseSchedulerConfig) Validate() error {
	if c.Config == nil {
		return fmt.Errorf("the scheduler configuration of a release has no values")
	}
	return validateOperatorFields("scheduler configuration", c.Fields, func(f string) bool {
		_, ok := schedulerConfigFields[f]
		return ok
	})
}

// Validate checks the payload of an autopilot configuration of a release.
func (c *ReleaseAutopilotConfig) Validate() error {
	if c.Config == nil {
		return fmt.Errorf("the autopilot configuration of a release has no values")
	}
	return validateOperatorFields("autopilot configuration", c.Fields, func(f string) bool {
		_, ok := autopilotConfigFields[f]
		return ok
	})
}

// Copy returns a copy of the payload.
func (c *ReleaseSchedulerConfig) Copy() *ReleaseSchedulerConfig {
	if c == nil {
		return nil
	}
	return &ReleaseSchedulerConfig{Fields: slices.Clone(c.Fields), Config: c.Config.Copy()}
}

// Copy returns a copy of the payload.
func (c *ReleaseAutopilotConfig) Copy() *ReleaseAutopilotConfig {
	if c == nil {
		return nil
	}
	return &ReleaseAutopilotConfig{Fields: slices.Clone(c.Fields), Config: c.Config.Copy()}
}

// Values returns the values of the fields of the payload by name; a field
// that is unknown is left out.
func (c *ReleaseSchedulerConfig) Values() map[string]any {
	out := make(map[string]any, len(c.Fields))
	for _, f := range c.Fields {
		if field, ok := schedulerConfigFields[f]; ok && c.Config != nil {
			out[f] = field.get(c.Config)
		}
	}
	return out
}

// Values returns the values of the fields of the payload by name; a field
// that is unknown is left out. Durations are their text ("10s").
func (c *ReleaseAutopilotConfig) Values() map[string]any {
	out := make(map[string]any, len(c.Fields))
	for _, f := range c.Fields {
		if field, ok := autopilotConfigFields[f]; ok && c.Config != nil {
			v := field.get(c.Config)
			if d, isDuration := v.(time.Duration); isDuration {
				v = d.String()
			}
			out[f] = v
		}
	}
	return out
}

// Over returns a copy of live with the fields of the payload set to its
// values: the configuration a release writes.
func (c *ReleaseSchedulerConfig) Over(live *SchedulerConfiguration) *SchedulerConfiguration {
	out := live.Copy()
	for _, f := range c.Fields {
		if field, ok := schedulerConfigFields[f]; ok {
			field.set(out, c.Config)
		}
	}
	return out
}

// Over returns a copy of live with the fields of the payload set to its
// values: the configuration a release writes.
func (c *ReleaseAutopilotConfig) Over(live *AutopilotConfig) *AutopilotConfig {
	out := live.Copy()
	for _, f := range c.Fields {
		if field, ok := autopilotConfigFields[f]; ok {
			field.set(out, c.Config)
		}
	}
	return out
}
