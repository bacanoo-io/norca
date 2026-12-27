// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package rebalancer holds the rebalancer of a Norca region: the settings of
// the server's rebalancer block, and the planner and controller built on them.
package rebalancer

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// minInterval is the shortest interval between two passes. A pass of a large region
// can take that long, and a drain takes minutes.
const minInterval = 30 * time.Second

const (
	// AfterDrainEligible leaves a drained node eligible for placements.
	AfterDrainEligible = "eligible"
	// AfterDrainIneligible marks a drained node ineligible.
	AfterDrainIneligible = "ineligible"

	// ScopeDatacenter lets the rebalancer move work inside a datacenter.
	ScopeDatacenter = "datacenter"
	// ScopeRegion lets the rebalancer move work across the datacenters of
	// the region.
	ScopeRegion = "region"

	// TriggerFragmentation drains a node of a fragmented unit when that makes
	// the largest free block of the unit larger.
	TriggerFragmentation = "fragmentation"
	// TriggerBlocked drains a node only when that makes room for blocked work.
	TriggerBlocked = "blocked"
)

// Config is the configuration of the rebalancer.
type Config struct {
	// Enabled starts the rebalancer on the leader.
	Enabled bool

	// DryRun makes the rebalancer decide and publish its decisions while
	// it writes nothing at all: it starts, cancels and restores no drain.
	// A reload that turns it on while a rebalance drain runs therefore also
	// suspends the cancel and the restore of that drain until it is off
	// again.
	DryRun bool

	// Interval is how often the rebalancer looks at the pools, at least minInterval.
	Interval time.Duration

	// MaxConcurrentDrains is the number of rebalance drains that may run at
	// the same time.
	MaxConcurrentDrains int

	// DrainTimeout is how long a rebalance drain may take before it is
	// canceled.
	DrainTimeout time.Duration

	// FragmentationThreshold is the fragmentation of a pool above which it
	// is rebalanced.
	FragmentationThreshold float64

	// MinImprovement is the smallest improvement that makes a drain worth
	// starting: how much larger the largest free block of CPU or of memory
	// on one node gets, as a share of the drained node. It does not depend
	// on the number of nodes. It does not apply with
	// AfterDrainIneligible.
	MinImprovement float64

	// MaxCandidateUtilization is the highest utilization of a node that may
	// be drained.
	MaxCandidateUtilization float64

	// MaxTargetUtilization is the highest utilization a node may reach by
	// receiving the work of a drained one.
	MaxTargetUtilization float64

	// MaxScoreLoss is the most one allocation may lose, by a drain, of the
	// score the scheduler gives it for its own preferences: affinity, spread,
	// not sharing a node with others of its group. It is a limit and not a
	// share, so it may be above 1.
	MaxScoreLoss float64

	// NodeCooldown is how long a node is left alone after a rebalance drain.
	NodeCooldown time.Duration

	// NodePools are the node pools that are rebalanced; empty means all.
	NodePools []string

	// MinPoolNodes is the smallest number of nodes a pool needs to be
	// rebalanced.
	MinPoolNodes int

	// CancelOnBlockedEvals cancels a rebalance drain when the replacement of
	// an allocation it moved finds no place.
	CancelOnBlockedEvals bool

	// AfterDrain is the eligibility of a node once its drain is done:
	// AfterDrainEligible or AfterDrainIneligible.
	AfterDrain string

	// Scope is where work may move: ScopeDatacenter or ScopeRegion.
	Scope string

	// Trigger is what a drain is started for: TriggerFragmentation or
	// TriggerBlocked. With TriggerBlocked neither FragmentationThreshold nor
	// MinImprovement applies, and AfterDrain must be AfterDrainEligible.
	Trigger string
}

// DefaultConfig returns the default configuration: off, with the settings
// of a careful rebalancer.
func DefaultConfig() *Config {
	return &Config{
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
	}
}

// Copy returns a deep copy of the configuration.
func (c *Config) Copy() *Config {
	if c == nil {
		return nil
	}
	nc := *c
	nc.NodePools = slices.Clone(c.NodePools)
	return &nc
}

// Validate checks the configuration and returns every fault it finds, in
// the order of the settings table.
func (c *Config) Validate() error {
	var errs []error
	if c.Interval < minInterval {
		errs = append(errs, fmt.Errorf("rebalancer.interval must be at least %s, not %s", minInterval, c.Interval))
	}
	if c.MaxConcurrentDrains < 1 {
		errs = append(errs, fmt.Errorf("rebalancer.max_concurrent_drains must be at least 1, not %d", c.MaxConcurrentDrains))
	}
	if c.DrainTimeout <= 0 {
		errs = append(errs, fmt.Errorf("rebalancer.drain_timeout must be greater than 0, not %s", c.DrainTimeout))
	}
	for _, r := range []struct {
		key   string
		value float64
	}{
		{"fragmentation_threshold", c.FragmentationThreshold},
		{"min_improvement", c.MinImprovement},
		{"max_candidate_utilization", c.MaxCandidateUtilization},
		{"max_target_utilization", c.MaxTargetUtilization},
	} {
		// Written so that NaN fails too.
		if !(r.value >= 0 && r.value <= 1) {
			errs = append(errs, fmt.Errorf("rebalancer.%s must be between 0 and 1, not %g", r.key, r.value))
		}
	}
	if c.MaxCandidateUtilization >= c.MaxTargetUtilization {
		errs = append(errs, fmt.Errorf("rebalancer.max_candidate_utilization must be less than rebalancer.max_target_utilization, not %g >= %g",
			c.MaxCandidateUtilization, c.MaxTargetUtilization))
	}
	// Written so that NaN fails too.
	if !(c.MaxScoreLoss >= 0) || math.IsInf(c.MaxScoreLoss, 1) {
		errs = append(errs, fmt.Errorf("rebalancer.max_score_loss must be a number of at least 0, not %g", c.MaxScoreLoss))
	}
	if c.NodeCooldown < 0 {
		errs = append(errs, fmt.Errorf("rebalancer.node_cooldown must not be negative, not %s", c.NodeCooldown))
	}
	if c.MinPoolNodes < 2 {
		errs = append(errs, fmt.Errorf("rebalancer.min_pool_nodes must be at least 2, not %d", c.MinPoolNodes))
	}
	if c.AfterDrain != AfterDrainEligible && c.AfterDrain != AfterDrainIneligible {
		errs = append(errs, fmt.Errorf("rebalancer.after_drain must be %q or %q, not %q", AfterDrainEligible, AfterDrainIneligible, c.AfterDrain))
	}
	if c.Scope != ScopeDatacenter && c.Scope != ScopeRegion {
		errs = append(errs, fmt.Errorf("rebalancer.scope must be %q or %q, not %q", ScopeDatacenter, ScopeRegion, c.Scope))
	}
	if c.Trigger != TriggerFragmentation && c.Trigger != TriggerBlocked {
		errs = append(errs, fmt.Errorf("rebalancer.trigger must be %q or %q, not %q", TriggerFragmentation, TriggerBlocked, c.Trigger))
	}
	// An ineligible node would be kept from the work it was emptied for.
	if c.Trigger == TriggerBlocked && c.AfterDrain == AfterDrainIneligible {
		errs = append(errs, fmt.Errorf("rebalancer.after_drain must be %q with rebalancer.trigger = %q", AfterDrainEligible, TriggerBlocked))
	}
	return errors.Join(errs...)
}
