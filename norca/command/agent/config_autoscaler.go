// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/mitchellh/copystructure"
)

// AutoscalerConfig is the server's autoscaler block. It configures the
// built-in autoscaler that runs on the leader.
type AutoscalerConfig struct {
	// Enabled starts the built-in autoscaler on the leader; on when not
	// set. It can be changed with a configuration reload.
	Enabled *bool `hcl:"enabled"`

	// DefaultEngine is the engine of scaling policies that do not set one:
	// "builtin" (default) or "external".
	DefaultEngine string `hcl:"default_engine"`

	// MinEvalInterval is the lower bound of a policy's evaluation_interval.
	MinEvalInterval string `hcl:"min_eval_interval"`

	// MinCooldown is the lower bound of a builtin policy's cooldown.
	MinCooldown string `hcl:"min_cooldown"`

	// DefaultEvaluationInterval and DefaultCooldown apply to policies that
	// do not set evaluation_interval or cooldown.
	DefaultEvaluationInterval string `hcl:"default_evaluation_interval"`
	DefaultCooldown           string `hcl:"default_cooldown"`

	// PluginDir is the directory of external autoscaler plugins: APM and
	// strategy plugins built with the Nomad Autoscaler plugin SDK.
	PluginDir string `hcl:"plugin_dir"`

	// EvalWorkers is the number of policy evaluations that may run in
	// parallel.
	EvalWorkers int `hcl:"eval_workers"`

	// RateLimit and RateLimitBurst configure the cluster-wide token bucket on
	// scaling actions.
	RateLimit      float64 `hcl:"rate_limit"`
	RateLimitBurst int     `hcl:"rate_limit_burst"`

	// SettleTimeout is the longest time a target that does not run what
	// was asked for (allocations starting, waiting for capacity, migrating
	// or being replaced) is kept from being scaled down.
	SettleTimeout string `hcl:"settle_timeout"`

	// HoldWarn is how long a policy is held for the same reason (a
	// deployment, canaries, a group that does not settle, ...) before a
	// ScalingHeld event tells about it.
	HoldWarn string `hcl:"hold_warn"`

	// MetricsWindow is how long the leader keeps the task group usage
	// reported by clients (norca.cpu, norca.memory, ...).
	MetricsWindow string `hcl:"metrics_window"`

	// ClientMetricsInterval is the aggregation window of the task group
	// usage on the clients and the interval of their reports.
	ClientMetricsInterval string `hcl:"client_metrics_interval"`

	// ReportedTTLMax is the longest TTL a report of values may ask for.
	ReportedTTLMax string `hcl:"reported_ttl_max"`

	// APMs configures named APM instances, such as a Prometheus server.
	APMs []*AutoscalerPluginConfig `hcl:"apm"`

	// Strategies configures named strategy instances, such as external
	// strategy plugins.
	Strategies []*AutoscalerPluginConfig `hcl:"strategy"`

	// NodeScaling are the settings of node scaling that concern the groups
	// of a pool together, or the whole region.
	NodeScaling *AutoscalerNodeScalingConfig `hcl:"node_scaling"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// AutoscalerNodeScalingConfig are the settings of node scaling.
type AutoscalerNodeScalingConfig struct {
	// Expander is the group of a pool that grows for work that can go to
	// several: spread (default), fill, priority or weighted.
	Expander string `hcl:"expander"`

	// Interval is how often the blocked work is looked at.
	Interval string `hcl:"interval"`

	Pools []*AutoscalerNodePoolConfig `hcl:"pool"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// AutoscalerNodePoolConfig overrides the node scaling settings of a pool.
type AutoscalerNodePoolConfig struct {
	Name     string `hcl:",key"`
	Expander string `hcl:"expander"`
	MaxNodes int    `hcl:"max_nodes"`
	MaxStep  int    `hcl:"max_step"`

	// MaxNodesCounts is what counts against max_nodes: "ready" (default:
	// of a group that is not healthy only the nodes it has) or "spec".
	MaxNodesCounts string `hcl:"max_nodes_counts"`

	// Balance makes the scale down of the pool lower the group furthest
	// above its share when a group is unneeded; on when not set.
	Balance *bool `hcl:"balance"`

	// ReserveDatacenterLoss makes the groups of the pool keep free what the
	// work of another datacenter of the pool would need of them; off when
	// not set.
	ReserveDatacenterLoss bool `hcl:"reserve_datacenter_loss"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// AutoscalerPluginConfig configures an autoscaler plugin instance.
type AutoscalerPluginConfig struct {
	Name   string                 `hcl:",key"`
	Driver string                 `hcl:"driver"`
	Args   []string               `hcl:"args"`
	Config map[string]interface{} `hcl:"config"`

	// Namespaces are the namespaces, or patterns of them, whose scaling
	// policies may use the source of an apm block; not set for all.
	Namespaces []string `hcl:"namespaces"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// Copy returns a deep copy of the plugin configuration.
func (p *AutoscalerPluginConfig) Copy() *AutoscalerPluginConfig {
	if p == nil {
		return nil
	}
	np := *p
	if p.Config != nil {
		c, err := copystructure.Copy(p.Config)
		if err != nil {
			panic(err.Error())
		}
		np.Config = c.(map[string]interface{})
	}
	np.Args = slices.Clone(p.Args)
	np.Namespaces = slices.Clone(p.Namespaces)
	np.ExtraKeysHCL = slices.Clone(p.ExtraKeysHCL)
	return &np
}

// Copy returns a deep copy of the autoscaler configuration.
func (a *AutoscalerConfig) Copy() *AutoscalerConfig {
	if a == nil {
		return nil
	}
	na := *a
	na.Enabled = pointer.Copy(a.Enabled)
	na.APMs = nil
	for _, p := range a.APMs {
		na.APMs = append(na.APMs, p.Copy())
	}
	na.Strategies = nil
	for _, p := range a.Strategies {
		na.Strategies = append(na.Strategies, p.Copy())
	}
	if a.NodeScaling != nil {
		ns := *a.NodeScaling
		ns.Pools = nil
		for _, p := range a.NodeScaling.Pools {
			np := *p
			np.ExtraKeysHCL = slices.Clone(p.ExtraKeysHCL)
			ns.Pools = append(ns.Pools, &np)
		}
		ns.ExtraKeysHCL = slices.Clone(a.NodeScaling.ExtraKeysHCL)
		na.NodeScaling = &ns
	}
	na.ExtraKeysHCL = slices.Clone(a.ExtraKeysHCL)
	return &na
}

// Merge merges b into a copy of a. APM blocks of b replace those of a with
// the same name.
func (a *AutoscalerConfig) Merge(b *AutoscalerConfig) *AutoscalerConfig {
	if a == nil {
		return b.Copy()
	}
	result := a.Copy()
	if b == nil {
		return result
	}

	if b.Enabled != nil {
		result.Enabled = pointer.Copy(b.Enabled)
	}
	if b.DefaultEngine != "" {
		result.DefaultEngine = b.DefaultEngine
	}
	if b.MinEvalInterval != "" {
		result.MinEvalInterval = b.MinEvalInterval
	}
	if b.MinCooldown != "" {
		result.MinCooldown = b.MinCooldown
	}
	if b.DefaultEvaluationInterval != "" {
		result.DefaultEvaluationInterval = b.DefaultEvaluationInterval
	}
	if b.DefaultCooldown != "" {
		result.DefaultCooldown = b.DefaultCooldown
	}
	if b.PluginDir != "" {
		result.PluginDir = b.PluginDir
	}
	if b.EvalWorkers != 0 {
		result.EvalWorkers = b.EvalWorkers
	}
	if b.RateLimit != 0 {
		result.RateLimit = b.RateLimit
	}
	if b.RateLimitBurst != 0 {
		result.RateLimitBurst = b.RateLimitBurst
	}
	if b.SettleTimeout != "" {
		result.SettleTimeout = b.SettleTimeout
	}
	if b.HoldWarn != "" {
		result.HoldWarn = b.HoldWarn
	}
	if b.MetricsWindow != "" {
		result.MetricsWindow = b.MetricsWindow
	}
	if b.ClientMetricsInterval != "" {
		result.ClientMetricsInterval = b.ClientMetricsInterval
	}
	if b.ReportedTTLMax != "" {
		result.ReportedTTLMax = b.ReportedTTLMax
	}
	if b.NodeScaling != nil {
		// The block of b replaces the one of a, pool blocks of the same
		// name included.
		ns := *b.NodeScaling
		ns.Pools = nil
		for _, p := range b.NodeScaling.Pools {
			np := *p
			ns.Pools = append(ns.Pools, &np)
		}
		result.NodeScaling = &ns
	}
	result.APMs = mergePluginConfigs(result.APMs, b.APMs)
	result.Strategies = mergePluginConfigs(result.Strategies, b.Strategies)
	return result
}

// mergePluginConfigs merges the plugin blocks of b into a: blocks of b
// replace those of a with the same name.
func mergePluginConfigs(a, b []*AutoscalerPluginConfig) []*AutoscalerPluginConfig {
	for _, bp := range b {
		replaced := false
		for i, rp := range a {
			if rp.Name == bp.Name {
				a[i] = bp.Copy()
				replaced = true
				break
			}
		}
		if !replaced {
			a = append(a, bp.Copy())
		}
	}
	return a
}

// toServerConfig converts the agent configuration into the server's
// autoscaler configuration, applying defaults and validating it.
func (a *AutoscalerConfig) toServerConfig() (*autoscaler.Config, error) {
	cfg := autoscaler.DefaultConfig()
	if a == nil {
		return cfg, nil
	}

	if a.Enabled != nil {
		cfg.Enabled = *a.Enabled
	}
	if a.DefaultEngine != "" {
		cfg.DefaultEngine = a.DefaultEngine
	}

	durations := []struct {
		name  string
		value string
		field *time.Duration
	}{
		{"min_eval_interval", a.MinEvalInterval, &cfg.MinEvalInterval},
		{"min_cooldown", a.MinCooldown, &cfg.MinCooldown},
		{"default_evaluation_interval", a.DefaultEvaluationInterval, &cfg.DefaultEvaluationInterval},
		{"default_cooldown", a.DefaultCooldown, &cfg.DefaultCooldown},
		{"settle_timeout", a.SettleTimeout, &cfg.SettleTimeout},
		{"hold_warn", a.HoldWarn, &cfg.HoldWarn},
		{"metrics_window", a.MetricsWindow, &cfg.MetricsWindow},
		{"client_metrics_interval", a.ClientMetricsInterval, &cfg.ClientMetricsInterval},
		{"reported_ttl_max", a.ReportedTTLMax, &cfg.ReportedTTLMax},
	}
	for _, d := range durations {
		if d.value == "" {
			continue
		}
		v, err := time.ParseDuration(d.value)
		if err != nil {
			return nil, fmt.Errorf("autoscaler.%s can't parse time duration %s", d.name, d.value)
		}
		*d.field = v
	}

	cfg.PluginDir = a.PluginDir
	if a.EvalWorkers != 0 {
		cfg.EvalWorkers = a.EvalWorkers
	}
	if a.RateLimit != 0 {
		cfg.RateLimit = a.RateLimit
	}
	if a.RateLimitBurst != 0 {
		cfg.RateLimitBurst = a.RateLimitBurst
	}

	if ns := a.NodeScaling; ns != nil {
		interval := time.Duration(0)
		if ns.Interval != "" {
			v, err := time.ParseDuration(ns.Interval)
			if err != nil {
				return nil, fmt.Errorf("autoscaler.node_scaling.interval can't parse time duration %s", ns.Interval)
			}
			interval = v
		}
		cfg.NodeScaling = &autoscaler.NodeScalingConfig{
			Expander: ns.Expander,
			Interval: interval,
			Pools:    map[string]*autoscaler.NodePoolScaling{},
		}
		for _, p := range ns.Pools {
			cfg.NodeScaling.Pools[p.Name] = &autoscaler.NodePoolScaling{
				Expander: p.Expander, MaxNodes: p.MaxNodes, MaxStep: p.MaxStep,
				MaxNodesCounts: p.MaxNodesCounts, Balance: p.Balance,
				ReserveDatacenterLoss: p.ReserveDatacenterLoss,
			}
		}
	}
	for _, p := range a.APMs {
		cfg.APMs = append(cfg.APMs, p.toServerConfig())
	}
	for _, p := range a.Strategies {
		cfg.Strategies = append(cfg.Strategies, p.toServerConfig())
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid autoscaler configuration: %w", err)
	}
	return cfg, nil
}

// toServerConfig converts a plugin block into the server's plugin
// configuration. The driver defaults to the name of the block.
func (p *AutoscalerPluginConfig) toServerConfig() *autoscaler.PluginConfig {
	pc := &autoscaler.PluginConfig{
		Name:   p.Name,
		Driver: p.Driver,
		Args:   slices.Clone(p.Args),
		Config: make(map[string]string, len(p.Config)),

		Namespaces: slices.Clone(p.Namespaces),
	}
	if pc.Driver == "" {
		pc.Driver = p.Name
	}
	for k, v := range p.Config {
		pc.Config[k] = fmt.Sprintf("%v", v)
	}
	return pc
}
