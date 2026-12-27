// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	multierror "github.com/hashicorp/go-multierror"
)

const (
	// DefaultEvaluationInterval is used when a policy does not set
	// evaluation_interval. Same as the external autoscaler.
	DefaultEvaluationInterval = 10 * time.Second

	// DefaultCooldown is used when a policy does not set cooldown. Same as
	// the external autoscaler.
	DefaultCooldown = 5 * time.Minute

	// DefaultMinEvalInterval is the lower bound enforced on the evaluation
	// interval of builtin policies.
	DefaultMinEvalInterval = 10 * time.Second

	// DefaultMinCooldown is the lower bound enforced on the cooldowns of
	// builtin policies at submission.
	DefaultMinCooldown = 10 * time.Second

	// DefaultEvalWorkers is the number of policy evaluations that may run in
	// parallel on the leader.
	DefaultEvalWorkers = 10

	// DefaultRateLimit and DefaultRateLimitBurst configure the cluster-wide
	// token bucket that limits scaling actions (Job.Scale calls).
	DefaultRateLimit      = 10.0
	DefaultRateLimitBurst = 50

	// DefaultOscillationWindow, DefaultOscillationThreshold and
	// DefaultOscillationSuspend configure the oscillation protection: if a
	// task group changes scaling direction Threshold times within Window, it
	// is suspended for Suspend.
	DefaultOscillationWindow    = 10 * time.Minute
	DefaultOscillationThreshold = 3
	DefaultOscillationSuspend   = 15 * time.Minute

	// DefaultSettleTimeout is the longest time a target that does not run
	// what was asked for (allocations starting, waiting for capacity,
	// migrating or being replaced) is kept from being scaled down.
	//
	// It is as long as a node is on its way at most (wayTime): 15 minutes to join, and 5 for
	// the provider and the operator. With less, a target was scaled down while the node
	// that it asked for was still to join (Norca).
	DefaultSettleTimeout = 20 * time.Minute

	// DefaultCooldownOnScaleUp is the cooldown after a scale up of a policy that sets
	// none, unless its cooldown is shorter (Norca). It is twice the default window of the
	// metrics: with less, the values of before the new allocations ran ask for more again.
	// A node group waits for its whole cooldown.
	DefaultCooldownOnScaleUp = 2 * time.Minute

	// DefaultMetricsWindow is how long the leader keeps the task group usage
	// reported by clients (norca.cpu, norca.memory, ...).
	DefaultMetricsWindow = 5 * time.Minute

	// DefaultClientMetricsInterval is the aggregation window of the task
	// group usage on the clients, which is also how often they send it.
	DefaultClientMetricsInterval = 10 * time.Second

	// DefaultReportedTTLMax is the longest time the values an operator
	// reports may stay current.
	DefaultReportedTTLMax = 5 * time.Minute

	// minClientMetricsInterval bounds the client reports to protect the
	// leader.
	minClientMetricsInterval = time.Second
)

// PluginConfig configures a plugin instance, such as an APM.
type PluginConfig struct {
	// Name is the name used by policies to reference the plugin (the source
	// of a check).
	Name string

	// Driver selects the plugin implementation.
	Driver string

	// Args are the command line arguments of an external plugin binary.
	Args []string

	// Config is passed to the plugin's SetConfig.
	Config map[string]string

	// Namespaces are the namespaces, or patterns of them, whose policies may
	// use an APM; nil for all. The usage of task groups is open to every
	// namespace, so an APM of the nomad-apm driver has none. For the source
	// norca, the values of the whole cluster, a block sets nothing else.
	Namespaces []string
}

// Copy returns a deep copy of the plugin configuration.
func (p *PluginConfig) Copy() *PluginConfig {
	if p == nil {
		return nil
	}
	np := *p
	np.Args = slices.Clone(p.Args)
	np.Config = maps.Clone(p.Config)
	np.Namespaces = slices.Clone(p.Namespaces)
	return &np
}

// equal reports whether two plugin configurations are the same.
func (p *PluginConfig) equal(o *PluginConfig) bool {
	return p.Name == o.Name && p.Driver == o.Driver &&
		slices.Equal(p.Args, o.Args) && maps.Equal(p.Config, o.Config) &&
		slices.Equal(p.Namespaces, o.Namespaces)
}

// Config is the configuration of the built-in autoscaler. It is set from the
// server's autoscaler block.
type Config struct {
	// Enabled starts the built-in autoscaler on the leader (default).
	Enabled bool

	// DefaultEngine is the engine of policies that do not set one: "builtin"
	// (default) or "external".
	DefaultEngine string

	// MinEvalInterval is the lower bound of a policy's evaluation interval.
	MinEvalInterval time.Duration

	// MinCooldown is the lower bound of a policy's cooldown and
	// cooldown_on_scale_up.
	MinCooldown time.Duration

	// DefaultEvaluationInterval and DefaultCooldown are applied to policies
	// that do not set them.
	DefaultEvaluationInterval time.Duration
	DefaultCooldown           time.Duration

	// PluginDir is the directory of the external plugin binaries: APM and
	// strategy plugins built with the Nomad Autoscaler plugin SDK.
	PluginDir string

	// EvalWorkers bounds the number of parallel policy evaluations.
	EvalWorkers int

	// RateLimit (actions per second) and RateLimitBurst configure the token
	// bucket on scaling actions.
	RateLimit      float64
	RateLimitBurst int

	// Oscillation protection settings.
	OscillationWindow    time.Duration
	OscillationThreshold int
	OscillationSuspend   time.Duration

	// SettleTimeout is the longest time a target that is not settled is
	// kept from being scaled down. After it a count that never came to run
	// no longer holds the target.
	SettleTimeout time.Duration

	// HoldWarn is how long a policy is held for the same reason (see the
	// Hold constants) before a ScalingHeld event tells about it.
	HoldWarn time.Duration

	// MetricsWindow is how long the leader keeps the task group usage
	// reported by clients. After a leader change the built-in metrics report
	// insufficient data until one full window has been collected.
	MetricsWindow time.Duration

	// ClientMetricsInterval is the aggregation window of the task group
	// usage on the clients and the interval of their reports.
	ClientMetricsInterval time.Duration

	// ReportedTTLMax is the longest TTL a report of values may ask for; a
	// longer one is refused.
	ReportedTTLMax time.Duration

	// APMs configures named APM plugin instances in addition to the always
	// available "nomad-apm".
	APMs []*PluginConfig

	// Strategies configures named strategy plugin instances in addition to
	// the always available built-in strategies.
	Strategies []*PluginConfig

	// NodeScaling are the settings of node scaling that concern the groups
	// of a pool together, or the whole region.
	NodeScaling *NodeScalingConfig
}

// DefaultConfig returns the default configuration. The built-in autoscaler
// is enabled, and policies that do not set an engine belong to the builtin
// engine: the external engine is used only when it is set explicitly.
func DefaultConfig() *Config {
	return &Config{
		Enabled:                   true,
		DefaultEngine:             structs.ScalingPolicyEngineBuiltin,
		MinEvalInterval:           DefaultMinEvalInterval,
		MinCooldown:               DefaultMinCooldown,
		DefaultEvaluationInterval: DefaultEvaluationInterval,
		DefaultCooldown:           DefaultCooldown,
		EvalWorkers:               DefaultEvalWorkers,
		RateLimit:                 DefaultRateLimit,
		RateLimitBurst:            DefaultRateLimitBurst,
		OscillationWindow:         DefaultOscillationWindow,
		OscillationThreshold:      DefaultOscillationThreshold,
		OscillationSuspend:        DefaultOscillationSuspend,
		SettleTimeout:             DefaultSettleTimeout,
		HoldWarn:                  DefaultHoldWarn,
		MetricsWindow:             DefaultMetricsWindow,
		ClientMetricsInterval:     DefaultClientMetricsInterval,
		ReportedTTLMax:            DefaultReportedTTLMax,
	}
}

// Copy returns a deep copy of the configuration.
func (c *Config) Copy() *Config {
	if c == nil {
		return nil
	}
	nc := *c
	nc.APMs = nil
	for _, a := range c.APMs {
		nc.APMs = append(nc.APMs, a.Copy())
	}
	nc.Strategies = nil
	for _, s := range c.Strategies {
		nc.Strategies = append(nc.Strategies, s.Copy())
	}
	if c.NodeScaling != nil {
		ns := *c.NodeScaling
		ns.Pools = map[string]*NodePoolScaling{}
		for name, p := range c.NodeScaling.Pools {
			np := *p
			ns.Pools[name] = &np
		}
		nc.NodeScaling = &ns
	}
	return &nc
}

// Validate checks the configuration for errors.
func (c *Config) Validate() error {
	var mErr *multierror.Error

	switch c.DefaultEngine {
	case structs.ScalingPolicyEngineBuiltin, structs.ScalingPolicyEngineExternal:
	default:
		mErr = multierror.Append(mErr, fmt.Errorf("default_engine must be %q or %q, got %q",
			structs.ScalingPolicyEngineBuiltin, structs.ScalingPolicyEngineExternal, c.DefaultEngine))
	}
	if c.MinEvalInterval <= 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("min_eval_interval must be greater than 0"))
	}
	if c.MinCooldown < 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("min_cooldown must not be negative"))
	}
	if c.DefaultEvaluationInterval <= 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("default_evaluation_interval must be greater than 0"))
	}
	if c.DefaultCooldown < 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("default_cooldown must not be negative"))
	}
	if c.EvalWorkers <= 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("eval_workers must be greater than 0"))
	}
	if c.RateLimit <= 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("rate_limit must be greater than 0"))
	}
	if c.RateLimitBurst <= 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("rate_limit_burst must be greater than 0"))
	}
	if c.OscillationWindow <= 0 || c.OscillationThreshold <= 0 || c.OscillationSuspend <= 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("oscillation protection settings must be greater than 0"))
	}
	if c.SettleTimeout <= 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("settle_timeout must be greater than 0"))
	}
	if c.HoldWarn <= 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("hold_warn must be greater than 0"))
	}
	if c.ClientMetricsInterval < minClientMetricsInterval {
		mErr = multierror.Append(mErr, fmt.Errorf("client_metrics_interval must be at least %s", minClientMetricsInterval))
	}
	if c.ReportedTTLMax <= 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("reported_ttl_max must be greater than 0"))
	}
	if c.MetricsWindow < c.ClientMetricsInterval {
		mErr = multierror.Append(mErr, fmt.Errorf("metrics_window must not be shorter than client_metrics_interval"))
	}

	if ns := c.NodeScaling; ns != nil {
		if !validExpander(ns.Expander) {
			mErr = multierror.Append(mErr, fmt.Errorf("node_scaling.expander must be spread, fill, priority or weighted, got %q", ns.Expander))
		}
		if ns.Interval < 0 {
			mErr = multierror.Append(mErr, fmt.Errorf("node_scaling.interval must not be negative"))
		}
		for name, p := range ns.Pools {
			if !validExpander(p.Expander) {
				mErr = multierror.Append(mErr, fmt.Errorf("node_scaling.pool %q: expander must be spread, fill, priority or weighted, got %q", name, p.Expander))
			}
			if p.MaxNodes < 0 || p.MaxStep < 0 {
				mErr = multierror.Append(mErr, fmt.Errorf("node_scaling.pool %q: max_nodes and max_step must not be negative", name))
			}
			switch p.MaxNodesCounts {
			case "", MaxNodesCountsReady, MaxNodesCountsSpec:
			default:
				mErr = multierror.Append(mErr, fmt.Errorf("node_scaling.pool %q: max_nodes_counts must be %s or %s, got %q",
					name, MaxNodesCountsReady, MaxNodesCountsSpec, p.MaxNodesCounts))
			}
		}
	}

	names := map[string]bool{plugins.InternalAPMNomad: true}
	for _, a := range c.APMs {
		if a.Name == "" {
			mErr = multierror.Append(mErr, fmt.Errorf("apm block must have a name"))
			continue
		}
		if a.Name != plugins.InternalAPMNomad && names[a.Name] {
			mErr = multierror.Append(mErr, fmt.Errorf("duplicate apm %q", a.Name))
		}
		names[a.Name] = true
		if err := validateSourceNamespaces(a); err != nil {
			mErr = multierror.Append(mErr, fmt.Errorf("apm %q: %w", a.Name, err))
		}
		// The norca source is the servers' own, the cluster gauges: a check
		// naming it never reads a block of that name, and with the
		// nomad-apm driver the block would take its place for every check.
		// Such a block can only say who may use the source.
		if a.Name == plugins.InternalAPMNorca {
			if a.Namespaces == nil || a.Driver != plugins.InternalAPMNorca || len(a.Args) > 0 || len(a.Config) > 0 {
				mErr = multierror.Append(mErr, fmt.Errorf(
					"apm %q: norca is a built-in apm name; give the block another name, or set only namespaces in it", a.Name))
			}
			continue
		}
		if !isBuiltinAPMDriver(a.Driver) && c.PluginDir == "" {
			mErr = multierror.Append(mErr, fmt.Errorf(
				"apm %q: driver %q is not a built-in plugin and plugin_dir is not set", a.Name, a.Driver))
		}
	}

	names = map[string]bool{}
	for _, s := range c.Strategies {
		if s.Name == "" {
			mErr = multierror.Append(mErr, fmt.Errorf("strategy block must have a name"))
			continue
		}
		if names[s.Name] {
			mErr = multierror.Append(mErr, fmt.Errorf("duplicate strategy %q", s.Name))
		}
		names[s.Name] = true
		if s.Namespaces != nil {
			mErr = multierror.Append(mErr, fmt.Errorf("strategy %q: namespaces is a setting of the apm blocks", s.Name))
		}
		// The backlog strategy is the one the reported values of an operator
		// are read with: a block of that name would take its place for every
		// policy, whichever driver it names.
		if s.Name == plugins.InternalStrategyBacklog {
			mErr = multierror.Append(mErr, fmt.Errorf(
				"strategy %q: backlog is a built-in strategy name; give the block another name", s.Name))
		} else if isBuiltinStrategyDriver(s.Name) && s.Driver != "" && s.Driver != s.Name {
			// A block named after another built-in strategy also takes its
			// place for every check naming it: with another driver, those
			// checks would run that driver without a word.
			mErr = multierror.Append(mErr, fmt.Errorf(
				"strategy %q: %s is a built-in strategy name; its block must use the driver %q, not %q",
				s.Name, s.Name, s.Name, s.Driver))
		}
		if !isBuiltinStrategyDriver(s.Driver) && c.PluginDir == "" {
			mErr = multierror.Append(mErr, fmt.Errorf(
				"strategy %q: driver %q is not a built-in plugin and plugin_dir is not set", s.Name, s.Driver))
		}
		// The built-in strategies read their options from the strategy
		// block of a check only: a config block here had no effect, without
		// a word (review finding ASP-13).
		if isBuiltinStrategyDriver(s.Driver) && len(s.Config) > 0 {
			mErr = multierror.Append(mErr, fmt.Errorf(
				"strategy %q: the built-in strategy %q takes no config block; set its options in the strategy block of the check",
				s.Name, s.Driver))
		}
	}

	return mErr.ErrorOrNil()
}

// builtinStrategies are the strategies that are always available.
var builtinStrategies = []string{
	plugins.InternalStrategyTargetValue,
	plugins.InternalStrategyThreshold,
	plugins.InternalStrategyFixedValue,
	plugins.InternalStrategyPassThrough,
	plugins.InternalStrategyBacklog,
}

func isBuiltinAPMDriver(driver string) bool {
	return driver == plugins.InternalAPMNomad || driver == plugins.InternalAPMPrometheus
}

func isBuiltinStrategyDriver(driver string) bool {
	return slices.Contains(builtinStrategies, driver)
}

// validateSourceNamespaces validates the namespaces of an apm block.
func validateSourceNamespaces(a *PluginConfig) error {
	switch {
	case a.Namespaces == nil:
		return nil
	case len(a.Namespaces) == 0:
		return errors.New("namespaces must not be empty; leave it out to open the source to every namespace")
	case slices.Contains(a.Namespaces, ""):
		return errors.New("namespaces has an empty name")
	case a.Driver == plugins.InternalAPMNomad:
		return errors.New("namespaces can't be set for the driver nomad-apm, the usage of task groups is open to every namespace")
	}
	return nil
}

// sourceDenied returns a checkFaultError when the policies of a namespace may
// not use the source, by the namespaces of its apm block.
func (c *Config) sourceDenied(source, namespace string) error {
	for _, a := range c.APMs {
		if a.Name == source && !structs.AdmissionNamespaceMatches(a.Namespaces, namespace, true) {
			return &checkFaultError{fmt.Sprintf("the source %q is not open to the namespace %q "+
				"(namespaces of its apm block in the server configuration)", source, namespace)}
		}
	}
	return nil
}

// KnownSources returns the names of the APMs a check may use as source: the
// built-in nomad-apm and norca, and the configured (built-in or external)
// APMs.
func (c *Config) KnownSources() []string {
	names := []string{plugins.InternalAPMNomad, plugins.InternalAPMNorca}
	for _, a := range c.APMs {
		if !slices.Contains(names, a.Name) {
			names = append(names, a.Name)
		}
	}
	return names
}

// KnownStrategies returns the names of the strategies a check may use: the
// built-in strategies and the configured (built-in or external) ones.
func (c *Config) KnownStrategies() []string {
	names := slices.Clone(builtinStrategies)
	for _, s := range c.Strategies {
		if !slices.Contains(names, s.Name) {
			names = append(names, s.Name)
		}
	}
	return names
}

// NomadAPMNames returns the names of the APMs backed by the nomad-apm
// driver, including the always available nomad-apm.
func (c *Config) NomadAPMNames() []string {
	names := []string{plugins.InternalAPMNomad}
	for _, a := range c.APMs {
		if a.Driver == plugins.InternalAPMNomad && !slices.Contains(names, a.Name) {
			names = append(names, a.Name)
		}
	}
	return names
}

// StrategyDriver returns the driver of the named strategy, or "" if the
// strategy is unknown.
func (c *Config) StrategyDriver(name string) string {
	for _, s := range c.Strategies {
		if s.Name == name {
			return s.Driver
		}
	}
	if isBuiltinStrategyDriver(name) {
		return name
	}
	return ""
}

// PolicyEngine returns the engine responsible for the policy: the policy's
// own Engine, or defaultEngine when the policy does not set one.
func PolicyEngine(p *structs.ScalingPolicy, defaultEngine string) string {
	if p.Engine != "" {
		return p.Engine
	}
	if defaultEngine == "" {
		return structs.ScalingPolicyEngineBuiltin
	}
	return defaultEngine
}

// BoundsOnly reports whether a task group scaling policy only bounds the
// count of its group: it has no check, neither typed nor in its policy
// document, and no target block. No engine evaluates such a policy and it is
// not validated as a policy of the builtin engine; its min and max still
// bound norca job scale and job updates. The policy of a NodeGroup is never
// bounds-only: node scaling also acts on the blocked demand of its pool.
func BoundsOnly(p *structs.ScalingPolicy) bool {
	if p == nil || p.Target[structs.ScalingTargetNodeGroup] != "" || len(p.Checks) != 0 {
		return false
	}
	_, hasChecks := p.Policy[keyChecks]
	_, hasTarget := p.Policy[keyTarget]
	return !hasChecks && !hasTarget
}
