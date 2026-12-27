// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/rebalancer"
)

// RebalancerConfig is the server's rebalancer block. It configures the
// rebalancer that runs on the leader and drains the nodes of fragmented
// pools. Every setting that is not set keeps the default of
// rebalancer.DefaultConfig.
type RebalancerConfig struct {
	// Enabled starts the rebalancer on the leader; off when not set. It can
	// be changed with a configuration reload.
	Enabled *bool `hcl:"enabled"`

	// DryRun makes the rebalancer publish its decisions without draining.
	DryRun *bool `hcl:"dry_run"`

	// Interval is how often the pools are looked at, at least 30s.
	Interval string `hcl:"interval"`

	// MaxConcurrentDrains is the number of rebalance drains that may run
	// at the same time.
	MaxConcurrentDrains *int `hcl:"max_concurrent_drains"`

	// DrainTimeout is how long a rebalance drain may take.
	DrainTimeout string `hcl:"drain_timeout"`

	// FragmentationThreshold is the fragmentation above which a pool is
	// rebalanced. It is not used with Trigger "blocked".
	FragmentationThreshold *float64 `hcl:"fragmentation_threshold"`

	// MinImprovement is by how much a drain must enlarge the largest free
	// block of CPU or of memory on one node, as a share of the drained node. It
	// is not used with Trigger "blocked".
	MinImprovement *float64 `hcl:"min_improvement"`

	// MaxCandidateUtilization is the highest utilization of a node that
	// may be drained.
	MaxCandidateUtilization *float64 `hcl:"max_candidate_utilization"`

	// MaxTargetUtilization is the highest utilization a node may reach by
	// taking over drained work.
	MaxTargetUtilization *float64 `hcl:"max_target_utilization"`

	// MaxScoreLoss is the most one allocation may lose of the score the
	// scheduler gives it for its preferences.
	MaxScoreLoss *float64 `hcl:"max_score_loss"`

	// NodeCooldown is how long a drained node is left alone.
	NodeCooldown string `hcl:"node_cooldown"`

	// NodePools are the pools that are rebalanced; all when empty.
	NodePools []string `hcl:"node_pools"`

	// MinPoolNodes is the smallest pool that is rebalanced.
	MinPoolNodes *int `hcl:"min_pool_nodes"`

	// CancelOnBlockedEvals cancels a drain, at the next pass, when the
	// replacement of an allocation it moved finds no place: an evaluation
	// of the job, created after the drain started, is blocked for its group.
	CancelOnBlockedEvals *bool `hcl:"cancel_on_blocked_evals"`

	// AfterDrain is the eligibility of a node after its drain: "eligible"
	// or "ineligible".
	AfterDrain string `hcl:"after_drain"`

	// Scope is where work may move: "datacenter" or "region".
	Scope string `hcl:"scope"`

	// Trigger is what a drain is started for: "fragmentation", or "blocked"
	// for work that waits and would have room on the drained node.
	Trigger string `hcl:"trigger"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// Copy returns a deep copy of the rebalancer configuration.
func (r *RebalancerConfig) Copy() *RebalancerConfig {
	if r == nil {
		return nil
	}
	nr := *r
	nr.Enabled = pointer.Copy(r.Enabled)
	nr.DryRun = pointer.Copy(r.DryRun)
	nr.MaxConcurrentDrains = pointer.Copy(r.MaxConcurrentDrains)
	nr.FragmentationThreshold = pointer.Copy(r.FragmentationThreshold)
	nr.MinImprovement = pointer.Copy(r.MinImprovement)
	nr.MaxCandidateUtilization = pointer.Copy(r.MaxCandidateUtilization)
	nr.MaxTargetUtilization = pointer.Copy(r.MaxTargetUtilization)
	nr.MaxScoreLoss = pointer.Copy(r.MaxScoreLoss)
	nr.NodePools = slices.Clone(r.NodePools)
	nr.MinPoolNodes = pointer.Copy(r.MinPoolNodes)
	nr.CancelOnBlockedEvals = pointer.Copy(r.CancelOnBlockedEvals)
	nr.ExtraKeysHCL = slices.Clone(r.ExtraKeysHCL)
	return &nr
}

// Merge merges b into a copy of r; what b sets wins, field by field.
func (r *RebalancerConfig) Merge(b *RebalancerConfig) *RebalancerConfig {
	if r == nil {
		return b.Copy()
	}
	result := r.Copy()
	if b == nil {
		return result
	}

	result.Enabled = pointer.Merge(result.Enabled, b.Enabled)
	result.DryRun = pointer.Merge(result.DryRun, b.DryRun)
	if b.Interval != "" {
		result.Interval = b.Interval
	}
	result.MaxConcurrentDrains = pointer.Merge(result.MaxConcurrentDrains, b.MaxConcurrentDrains)
	if b.DrainTimeout != "" {
		result.DrainTimeout = b.DrainTimeout
	}
	result.FragmentationThreshold = pointer.Merge(result.FragmentationThreshold, b.FragmentationThreshold)
	result.MinImprovement = pointer.Merge(result.MinImprovement, b.MinImprovement)
	result.MaxCandidateUtilization = pointer.Merge(result.MaxCandidateUtilization, b.MaxCandidateUtilization)
	result.MaxTargetUtilization = pointer.Merge(result.MaxTargetUtilization, b.MaxTargetUtilization)
	result.MaxScoreLoss = pointer.Merge(result.MaxScoreLoss, b.MaxScoreLoss)
	if b.NodeCooldown != "" {
		result.NodeCooldown = b.NodeCooldown
	}
	if b.NodePools != nil {
		result.NodePools = slices.Clone(b.NodePools)
	}
	result.MinPoolNodes = pointer.Merge(result.MinPoolNodes, b.MinPoolNodes)
	result.CancelOnBlockedEvals = pointer.Merge(result.CancelOnBlockedEvals, b.CancelOnBlockedEvals)
	if b.AfterDrain != "" {
		result.AfterDrain = b.AfterDrain
	}
	if b.Scope != "" {
		result.Scope = b.Scope
	}
	if b.Trigger != "" {
		result.Trigger = b.Trigger
	}
	return result
}

// toServerConfig converts the agent configuration into the server's
// rebalancer configuration, applying defaults and validating it. A nil block
// gives the defaults.
func (r *RebalancerConfig) toServerConfig() (*rebalancer.Config, error) {
	cfg := rebalancer.DefaultConfig()
	if r == nil {
		return cfg, nil
	}

	if r.Enabled != nil {
		cfg.Enabled = *r.Enabled
	}
	if r.DryRun != nil {
		cfg.DryRun = *r.DryRun
	}
	if r.MaxConcurrentDrains != nil {
		cfg.MaxConcurrentDrains = *r.MaxConcurrentDrains
	}
	if r.FragmentationThreshold != nil {
		cfg.FragmentationThreshold = *r.FragmentationThreshold
	}
	if r.MinImprovement != nil {
		cfg.MinImprovement = *r.MinImprovement
	}
	if r.MaxCandidateUtilization != nil {
		cfg.MaxCandidateUtilization = *r.MaxCandidateUtilization
	}
	if r.MaxTargetUtilization != nil {
		cfg.MaxTargetUtilization = *r.MaxTargetUtilization
	}
	if r.MaxScoreLoss != nil {
		cfg.MaxScoreLoss = *r.MaxScoreLoss
	}
	if r.MinPoolNodes != nil {
		cfg.MinPoolNodes = *r.MinPoolNodes
	}
	if r.CancelOnBlockedEvals != nil {
		cfg.CancelOnBlockedEvals = *r.CancelOnBlockedEvals
	}
	if r.NodePools != nil {
		cfg.NodePools = slices.Clone(r.NodePools)
	}
	if r.AfterDrain != "" {
		cfg.AfterDrain = r.AfterDrain
	}
	if r.Scope != "" {
		cfg.Scope = r.Scope
	}
	if r.Trigger != "" {
		cfg.Trigger = r.Trigger
	}

	durations := []struct {
		name  string
		value string
		field *time.Duration
	}{
		{"interval", r.Interval, &cfg.Interval},
		{"drain_timeout", r.DrainTimeout, &cfg.DrainTimeout},
		{"node_cooldown", r.NodeCooldown, &cfg.NodeCooldown},
	}
	for _, d := range durations {
		if d.value == "" {
			continue
		}
		v, err := time.ParseDuration(d.value)
		if err != nil {
			return nil, fmt.Errorf("rebalancer.%s can't parse time duration %s", d.name, d.value)
		}
		*d.field = v
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}
