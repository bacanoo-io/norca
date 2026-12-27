// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"math"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestConfig_Defaults(t *testing.T) {
	ci.Parallel(t)

	c := DefaultConfig()
	must.Eq(t, &Config{
		Enabled:                 false,
		DryRun:                  false,
		Interval:                5 * time.Minute,
		MaxConcurrentDrains:     1,
		DrainTimeout:            time.Hour,
		FragmentationThreshold:  0.5,
		MinImprovement:          0.1,
		MaxCandidateUtilization: 0.4,
		MaxTargetUtilization:    0.85,
		MaxScoreLoss:            0.5,
		NodeCooldown:            6 * time.Hour,
		NodePools:               []string{},
		MinPoolNodes:            3,
		CancelOnBlockedEvals:    true,
		AfterDrain:              AfterDrainEligible,
		Scope:                   ScopeDatacenter,
		Trigger:                 TriggerFragmentation,
	}, c)
	must.NoError(t, c.Validate())

	// Copy is deep.
	c.NodePools = []string{"web"}
	cp := c.Copy()
	cp.NodePools[0] = "db"
	must.Eq(t, []string{"web"}, c.NodePools)
}

func TestConfig_Validate(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		mutate func(c *Config)
		want   string
	}{
		{"interval", func(c *Config) { c.Interval = 0 }, "rebalancer.interval must be at least 30s, not 0s"},
		{"interval short", func(c *Config) { c.Interval = 30*time.Second - 1 }, "rebalancer.interval must be at least 30s, not 29.999999999s"},
		{"max_concurrent_drains", func(c *Config) { c.MaxConcurrentDrains = 0 }, "rebalancer.max_concurrent_drains must be at least 1, not 0"},
		{"drain_timeout", func(c *Config) { c.DrainTimeout = 0 }, "rebalancer.drain_timeout must be greater than 0, not 0s"},
		{"fragmentation_threshold low", func(c *Config) { c.FragmentationThreshold = -0.1 }, "rebalancer.fragmentation_threshold must be between 0 and 1, not -0.1"},
		{"fragmentation_threshold high", func(c *Config) { c.FragmentationThreshold = 1.1 }, "rebalancer.fragmentation_threshold must be between 0 and 1, not 1.1"},
		{"min_improvement low", func(c *Config) { c.MinImprovement = -0.1 }, "rebalancer.min_improvement must be between 0 and 1, not -0.1"},
		{"min_improvement high", func(c *Config) { c.MinImprovement = 1.1 }, "rebalancer.min_improvement must be between 0 and 1, not 1.1"},
		{"max_candidate_utilization low", func(c *Config) { c.MaxCandidateUtilization = -0.1 }, "rebalancer.max_candidate_utilization must be between 0 and 1, not -0.1"},
		{"max_candidate_utilization high", func(c *Config) { c.MaxCandidateUtilization = 1.1 }, "rebalancer.max_candidate_utilization must be between 0 and 1, not 1.1"},
		{"max_target_utilization low", func(c *Config) { c.MaxTargetUtilization = -0.1 }, "rebalancer.max_target_utilization must be between 0 and 1, not -0.1"},
		{"max_target_utilization high", func(c *Config) { c.MaxTargetUtilization = 1.1 }, "rebalancer.max_target_utilization must be between 0 and 1, not 1.1"},
		{"candidate vs target", func(c *Config) { c.MaxCandidateUtilization, c.MaxTargetUtilization = 0.85, 0.85 }, "rebalancer.max_candidate_utilization must be less than rebalancer.max_target_utilization, not 0.85 >= 0.85"},
		{"max_score_loss low", func(c *Config) { c.MaxScoreLoss = -0.1 }, "rebalancer.max_score_loss must be a number of at least 0, not -0.1"},
		{"max_score_loss no number", func(c *Config) { c.MaxScoreLoss = math.NaN() }, "rebalancer.max_score_loss must be a number of at least 0, not NaN"},
		{"max_score_loss infinite", func(c *Config) { c.MaxScoreLoss = math.Inf(1) }, "rebalancer.max_score_loss must be a number of at least 0, not +Inf"},
		{"node_cooldown", func(c *Config) { c.NodeCooldown = -time.Second }, "rebalancer.node_cooldown must not be negative, not -1s"},
		{"min_pool_nodes", func(c *Config) { c.MinPoolNodes = 1 }, `rebalancer.min_pool_nodes must be at least 2, not 1`},
		{"after_drain", func(c *Config) { c.AfterDrain = "delete" }, `rebalancer.after_drain must be "eligible" or "ineligible", not "delete"`},
		{"scope", func(c *Config) { c.Scope = "zone" }, `rebalancer.scope must be "datacenter" or "region", not "zone"`},
		{"trigger", func(c *Config) { c.Trigger = "always" }, `rebalancer.trigger must be "fragmentation" or "blocked", not "always"`},
		{"trigger with after_drain", func(c *Config) { c.Trigger, c.AfterDrain = TriggerBlocked, AfterDrainIneligible }, `rebalancer.after_drain must be "eligible" with rebalancer.trigger = "blocked"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.mutate(c)
			err := c.Validate()
			must.Error(t, err)
			// An out of range ratio may break the candidate/target rule too.
			must.StrContains(t, err.Error(), tc.want)
		})
	}

	shortest := DefaultConfig()
	shortest.Interval = 30 * time.Second
	must.NoError(t, shortest.Validate())

	// It is no ratio.
	for _, v := range []float64{0, 10} {
		c := DefaultConfig()
		c.MaxScoreLoss = v
		must.NoError(t, c.Validate())
	}

	for _, c := range []*Config{
		{Trigger: TriggerBlocked, AfterDrain: AfterDrainEligible},
		{Trigger: TriggerFragmentation, AfterDrain: AfterDrainIneligible},
	} {
		valid := DefaultConfig()
		valid.Trigger, valid.AfterDrain = c.Trigger, c.AfterDrain
		must.NoError(t, valid.Validate())
	}

	// Several faults are listed in the order of the table, every time.
	for range 20 {
		c := DefaultConfig()
		c.Scope = "zone"
		c.Interval = 0
		c.MinPoolNodes = 0
		c.MaxCandidateUtilization = c.MaxTargetUtilization
		c.MaxScoreLoss = -1
		c.NodeCooldown = -time.Second
		c.Trigger = "always"
		err := c.Validate()
		must.EqError(t, err, "rebalancer.interval must be at least 30s, not 0s\n"+
			"rebalancer.max_candidate_utilization must be less than rebalancer.max_target_utilization, not 0.85 >= 0.85\n"+
			"rebalancer.max_score_loss must be a number of at least 0, not -1\n"+
			"rebalancer.node_cooldown must not be negative, not -1s\n"+
			"rebalancer.min_pool_nodes must be at least 2, not 0\n"+
			`rebalancer.scope must be "datacenter" or "region", not "zone"`+"\n"+
			`rebalancer.trigger must be "fragmentation" or "blocked", not "always"`)
	}
}
