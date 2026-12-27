// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Parts of the check validation are ported from Nomad Autoscaler v0.6.0
// policy/nomad/validate.go (rules for query, query_window = "instant" and
// strategies without metrics), rewritten for the typed scaling policy.

package autoscaler

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/strategy/backlog"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/strategy/fixedvalue"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/strategy/passthrough"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/strategy/targetvalue"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/strategy/threshold"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	multierror "github.com/hashicorp/go-multierror"
)

// MaxChecks is the largest number of checks of the policy of a task group. The
// checks run one after the other, each with a query of its own. A stored policy
// with more of them goes on.
const MaxChecks = 20

// BuiltinMetrics returns the names of the metrics a check can use by name
// (see metrics.go).
func BuiltinMetrics() []string {
	names := slices.Collect(maps.Keys(builtinMetrics))
	sort.Strings(names)
	return names
}

// strategyConfigAliases are short names accepted for strategy parameters in
// the typed check form, keyed by strategy driver.
var strategyConfigAliases = map[string]map[string]string{
	plugins.InternalStrategyThreshold: {
		"upper": "upper_bound",
		"lower": "lower_bound",
	},
}

// strategyConfig returns the strategy parameters of a check for the
// strategy driver, with aliases resolved.
func strategyConfig(driver string, config map[string]string) map[string]string {
	out := maps.Clone(config)
	if out == nil {
		out = map[string]string{}
	}
	for alias, key := range strategyConfigAliases[driver] {
		if v, ok := out[alias]; ok {
			if _, set := out[key]; !set {
				out[key] = v
			}
			delete(out, alias)
		}
	}
	return out
}

// strategyValidators check the parameters of the built-in strategies.
var strategyValidators = map[string]func(map[string]string) error{
	plugins.InternalStrategyTargetValue: targetvalue.ValidateConfig,
	plugins.InternalStrategyThreshold:   threshold.ValidateConfig,
	plugins.InternalStrategyFixedValue:  fixedvalue.ValidateConfig,
	plugins.InternalStrategyPassThrough: passthrough.ValidateConfig,
	plugins.InternalStrategyBacklog:     backlog.ValidateConfig,
}

// TypedPolicy returns the policy with its typed fields filled from the
// untyped document if they are empty, and the errors of that conversion.
// The input is not modified.
func TypedPolicy(p *structs.ScalingPolicy) (*structs.ScalingPolicy, error) {
	if p.HasTypedPolicy() {
		return p, nil
	}
	tp := p.Copy()
	err := tp.FillTypedPolicy()
	return tp, err
}

// ScaleDuringDeployment returns what applies to scaling a task group while a
// deployment of its job is active: what its policy says, and when the policy
// says nothing, up_only for the built-in autoscaler scaling a policy of its
// own engine (isOwn) and never for everything else: a policy of the external
// engine, a scale by hand.
//
// The built-in autoscaler may scale up by default because scaling is not a
// new version of the job (state.ScaleJob): the deployment that runs goes on,
// and the allocations that are added are not its work. A load that grows
// during a rollout is the common case, and a group held at its count for the
// length of the rollout is what the policy is there to prevent.
func ScaleDuringDeployment(tp *structs.ScalingPolicy, isOwn bool) string {
	switch {
	case tp != nil && tp.ScaleDuringDeployment != "":
		return tp.ScaleDuringDeployment
	case isOwn:
		return structs.ScaleDuringDeploymentUpOnly
	}
	return structs.ScaleDuringDeploymentNever
}

// ValidatePolicy validates a task group scaling policy of the builtin engine
// against the configuration of the built-in autoscaler. It is used at job
// submission (job plan and job run) and before a policy is evaluated.
func ValidatePolicy(p *structs.ScalingPolicy, cfg *Config) error {
	return validatePolicy(p, cfg, true)
}

// validatePolicy validates a policy. The lower bounds of the evaluation
// interval and the cooldowns, the number of checks, the existence of the
// referenced plugins, who may use a source and the settings of a check that do
// not fit its source (a threshold trigger that can never be met, metric_scope)
// are only checked at admission; when a policy is loaded for evaluation the
// interval is raised to the minimum, the plugin host reports missing plugins
// and a check with such a source or setting fails when it runs.
func validatePolicy(p *structs.ScalingPolicy, cfg *Config, admission bool) error {
	var mErr *multierror.Error
	if p == nil || BoundsOnly(p) {
		return nil
	}
	if cfg == nil {
		cfg = DefaultConfig()
	}

	// The errors in the untyped document are only relevant if the typed
	// policy was derived from it.
	tp, err := TypedPolicy(p)
	if err == nil && p.HasTypedPolicy() && len(p.Policy) != 0 {
		derived := &structs.ScalingPolicy{Policy: p.Policy}
		if dErr := derived.FillTypedPolicy(); dErr != nil && derived.TypedPolicyEqual(p) {
			err = dErr
		}
	}
	if err != nil {
		mErr = multierror.Append(mErr, err)
	}

	if tp.Type != "" && tp.Type != structs.ScalingPolicyTypeHorizontal {
		mErr = multierror.Append(mErr, fmt.Errorf("policy type %q is not supported by the builtin engine", tp.Type))
	}
	if tp.Target[structs.ScalingTargetTask] != "" {
		mErr = multierror.Append(mErr, errors.New("task scaling policies are not supported by the builtin engine"))
	}
	if _, err := objectTargetFromPolicy(p); err != nil {
		mErr = multierror.Append(mErr, err)
	}
	if err := validateTargetName(p); err != nil {
		mErr = multierror.Append(mErr, err)
	}

	// A written 0 is lost in the typed policy, where it means not set: it would
	// become the default of the server, and for cooldown_on_scale_up
	// DefaultCooldownOnScaleUp or the cooldown of the policy.
	if admission {
		for _, b := range []struct {
			key   string
			least time.Duration
		}{
			{keyEvaluationInterval, cfg.MinEvalInterval},
			{keyCooldown, cfg.MinCooldown},
			{keyCooldownOnScaleUp, cfg.MinCooldown},
		} {
			if isZeroDuration(p.Policy[b.key]) {
				mErr = multierror.Append(mErr, fmt.Errorf("policy.%s must be at least %s, found 0 (leave it out for the default)",
					b.key, max(b.least, time.Second)))
			}
		}
	}

	if tp.EvaluationInterval < 0 {
		mErr = multierror.Append(mErr, errors.New("policy.evaluation_interval must not be negative"))
	} else if admission && tp.EvaluationInterval != 0 && tp.EvaluationInterval < cfg.MinEvalInterval {
		mErr = multierror.Append(mErr, fmt.Errorf("policy.evaluation_interval must be at least %s, found %s",
			cfg.MinEvalInterval, tp.EvaluationInterval))
	}
	for _, cd := range []struct {
		name  string
		value int64
	}{
		{"cooldown", int64(tp.Cooldown)},
		{"cooldown_on_scale_up", int64(tp.CooldownOnScaleUp)},
	} {
		switch {
		case cd.value < 0:
			mErr = multierror.Append(mErr, fmt.Errorf("policy.%s must not be negative", cd.name))
		case admission && cd.value != 0 && cd.value < int64(cfg.MinCooldown):
			mErr = multierror.Append(mErr, fmt.Errorf("policy.%s must be at least %s, found %s",
				cd.name, cfg.MinCooldown, time.Duration(cd.value)))
		}
	}
	if err := structs.ValidateScalingOnError(tp.OnCheckError); err != nil {
		mErr = multierror.Append(mErr, fmt.Errorf("policy.on_check_error %w", err))
	}
	if err := structs.ValidateScaleDuringDeployment(tp.ScaleDuringDeployment); err != nil {
		mErr = multierror.Append(mErr, fmt.Errorf("policy.scale_during_deployment %w", err))
	}

	if len(tp.Checks) == 0 {
		mErr = multierror.Append(mErr, errors.New("policy must have at least one check"))
	}
	if n := len(tp.Checks); admission && n > MaxChecks {
		mErr = multierror.Append(mErr, fmt.Errorf("policy has %d checks, at most %d are allowed", n, MaxChecks))
	}
	seen := map[string]bool{}
	for _, c := range tp.Checks {
		if c == nil {
			continue
		}
		if seen[c.Name] {
			mErr = multierror.Append(mErr, fmt.Errorf("duplicate check %q", c.Name))
		}
		seen[c.Name] = true
		if err := validateTypedCheck(c, cfg, admission); err != nil {
			mErr = multierror.Append(mErr, err)
		}
		if admission && cfg.StrategyDriver(c.Strategy) != plugins.InternalStrategyFixedValue {
			if err := cfg.sourceDenied(c.Source, p.Target[structs.ScalingTargetNamespace]); err != nil {
				mErr = multierror.Append(mErr, fmt.Errorf("check[%s]: %w", c.Name, err))
			}
		}
		// A shorter one is raised when the check is evaluated (maxPointAge).
		interval := cmp.Or(tp.EvaluationInterval, cfg.DefaultEvaluationInterval)
		if least := maxAgeIntervals * interval; admission && c.QueryMaxAge > 0 && c.QueryMaxAge < least {
			mErr = multierror.Append(mErr, fmt.Errorf("check[%s].query_max_age must be at least %d evaluation intervals (%s), found %s",
				c.Name, maxAgeIntervals, least, c.QueryMaxAge))
		}
	}

	// The schedule is only available in the untyped document.
	if err := validateSchedules(p.Policy, admission); err != nil {
		mErr = multierror.Append(mErr, err)
	}

	return mErr.ErrorOrNil()
}

// isZeroDuration reports whether a value of a policy document is a duration of
// 0, a text or a number of nanoseconds. A value that is not set is none.
func isZeroDuration(raw any) bool {
	switch v := raw.(type) {
	case string:
		d, err := time.ParseDuration(v)
		return err == nil && d == 0
	case int:
		return v == 0
	case int64:
		return v == 0
	case float64:
		return v == 0
	}
	return false
}

// validateTargetName returns an error for a target block the built-in
// autoscaler does not scale: a misspelled name, or the target of an external
// autoscaler, whose policies are not validated here.
func validateTargetName(p *structs.ScalingPolicy) error {
	blocks := parseBlocks(normalizeBlocks(p.Policy[keyTarget]))
	for _, name := range slices.Sorted(maps.Keys(blocks)) {
		if name != plugins.InternalTargetNomad && name != TargetCustomObject {
			return fmt.Errorf("policy.target: %q is not supported by the built-in autoscaler (available: %s, %s); "+
				"a policy with a target of an external autoscaler needs engine = %q",
				name, plugins.InternalTargetNomad, TargetCustomObject, structs.ScalingPolicyEngineExternal)
		}
	}
	return nil
}

// validateCheck validates one typed check.
func validateTypedCheck(c *structs.ScalingCheck, cfg *Config, admission bool) error {
	var mErr *multierror.Error
	path := fmt.Sprintf("check[%s]", c.Name)
	if c.Name == "" {
		path = "check"
		mErr = multierror.Append(mErr, errors.New("check must have a name"))
	}

	if err := structs.ValidateScalingOnError(c.OnError); err != nil {
		mErr = multierror.Append(mErr, fmt.Errorf("%s.on_error %w", path, err))
	}
	if c.QueryWindow < 0 || c.QueryWindowOffset < 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("%s: query windows must not be negative", path))
	}
	if c.QueryMaxAge < 0 {
		mErr = multierror.Append(mErr, fmt.Errorf("%s.query_max_age must not be negative", path))
	}

	if err := structs.ValidateScalingMetricScope(c.MetricScope); err != nil {
		mErr = multierror.Append(mErr, fmt.Errorf("%s.metric_scope %w", path, err))
	}

	// Strategy.
	driver := ""
	switch {
	case c.Strategy == "":
		mErr = multierror.Append(mErr, fmt.Errorf("%s: missing strategy", path))
	case admission && !slices.Contains(cfg.KnownStrategies(), c.Strategy):
		mErr = multierror.Append(mErr, fmt.Errorf("%s: unknown strategy %q (available: %s)",
			path, c.Strategy, strings.Join(cfg.KnownStrategies(), ", ")))
	default:
		driver = cfg.StrategyDriver(c.Strategy)
	}
	if validate, ok := strategyValidators[driver]; ok {
		if err := validate(strategyConfig(driver, c.StrategyConfig)); err != nil {
			mErr = multierror.Append(mErr, fmt.Errorf("%s: strategy %q: %w", path, c.Strategy, err))
		}
	}
	needsMetrics := driver != plugins.InternalStrategyFixedValue

	// Metric source.
	switch {
	case c.Metric != "":
		// Built-in metrics are computed by the leader from the usage pushed
		// by clients and served by the nomad-apm source.
		if !IsCheckMetric(c.Metric) {
			mErr = multierror.Append(mErr, fmt.Errorf("%s.metric must be one of %s, found %q",
				path, strings.Join(CheckMetricForms(), ", "), c.Metric))
		}
		if c.Query != "" {
			mErr = multierror.Append(mErr, fmt.Errorf("%s: only one of metric and query can be set", path))
		}
		if c.Source != "" && !slices.Contains(cfg.NomadAPMNames(), c.Source) {
			mErr = multierror.Append(mErr, fmt.Errorf("%s.metric requires the %s source", path, plugins.InternalAPMNomad))
		}
	case needsMetrics && c.Query == "":
		mErr = multierror.Append(mErr, fmt.Errorf("%s: strategy %q requires a query or a metric", path, c.Strategy))
	}
	if admission && c.Source != "" && !slices.Contains(cfg.KnownSources(), c.Source) {
		mErr = multierror.Append(mErr, fmt.Errorf("%s: unknown source %q (available: %s)",
			path, c.Source, strings.Join(cfg.KnownSources(), ", ")))
	}

	// Settings that do not fit the source are refused. A check that is stored
	// with them is evaluated, so that its status says why it does not act
	// (see loadCheckRunners).
	if admission {
		query := c.Query
		if c.Metric != "" {
			query = c.Metric
		}
		if err := checkMetricScope(c.MetricScope, c.Source, query, cfg.NomadAPMNames()); err != nil {
			mErr = multierror.Append(mErr, fmt.Errorf("%s: %w", path, err))
		}
	}
	if admission {
		if err := checkStrategyKeys(c.Strategy, c.StrategyConfig); err != nil {
			mErr = multierror.Append(mErr, fmt.Errorf("%s: %w", path, err))
		}
	}
	if admission && driver == plugins.InternalStrategyThreshold {
		if err := checkWithinBoundsTrigger(c.StrategyConfig, c.Source, c.QueryInstant, cfg.NomadAPMNames()); err != nil {
			mErr = multierror.Append(mErr, fmt.Errorf("%s: strategy %q: %w", path, c.Strategy, err))
		}
	}

	return mErr.ErrorOrNil()
}

// validateSchedules validates the schedule blocks of the untyped policy
// document, at policy and check level. A time that never comes is only refused
// at admission: a stored schedule with one is not active.
func validateSchedules(doc map[string]interface{}, admission bool) error {
	validate := func(s *sdk.ScalingPolicySchedule) error {
		if err := sdk.ValidateScalingPolicySchedule(s); err != nil || !admission {
			return err
		}
		return sdk.CheckScheduleComes(s)
	}
	var mErr *multierror.Error
	if s := parseSchedule(normalizeBlocks(doc[keySchedule])); s != nil {
		if err := validate(s); err != nil {
			mErr = multierror.Append(mErr, fmt.Errorf("policy.schedule: %w", err))
		}
	}
	for name, raw := range parseBlocks(normalizeBlocks(doc[keyChecks])) {
		check := parseBlock(normalizeBlocks(raw))
		if s := parseSchedule(normalizeBlocks(check[keySchedule])); s != nil {
			if err := validate(s); err != nil {
				mErr = multierror.Append(mErr, fmt.Errorf("check[%s].schedule: %w", name, err))
			}
		}
	}
	return mErr.ErrorOrNil()
}

// normalizeBlocks converts a []map[string]interface{} list, as produced by
// the HCL parsers before the job is encoded, into the []interface{} form the
// document has after JSON or msgpack decoding.
func normalizeBlocks(raw interface{}) interface{} {
	if list, ok := raw.([]map[string]interface{}); ok {
		out := make([]interface{}, len(list))
		for i := range list {
			out[i] = list[i]
		}
		return out
	}
	return raw
}

// evaluatedPolicy returns the policy the built-in autoscaler evaluates, and
// its typed policy: the untyped document parsed, with the fields of the typed
// policy set on it by applyTypedPolicy, so the typed checks replace those of
// the document when there are any. A nil cfg reads the strategy parameters
// without the configured strategy aliases.
func evaluatedPolicy(p *structs.ScalingPolicy, cfg *Config) (sdk.ScalingPolicy, *structs.ScalingPolicy) {
	if cfg == nil {
		cfg = &Config{}
	}
	tp, _ := TypedPolicy(p)
	sp := parsePolicy(p)
	applyTypedPolicy(&sp, tp, cfg)
	return sp, tp
}

// applyTypedPolicy sets the fields of the typed policy on a policy parsed
// from the untyped document. The schedule and the target only exist in the
// document; everything else comes from the typed policy when it is set.
func applyTypedPolicy(sp *sdk.ScalingPolicy, tp *structs.ScalingPolicy, cfg *Config) {
	if tp.EvaluationInterval != 0 {
		sp.EvaluationInterval = tp.EvaluationInterval
	}
	if tp.Cooldown != 0 {
		sp.Cooldown = tp.Cooldown
	}
	if tp.CooldownOnScaleUp != 0 {
		sp.CooldownOnScaleUp = tp.CooldownOnScaleUp
	}
	if tp.OnCheckError != "" {
		sp.OnCheckError = tp.OnCheckError
	}
	if len(tp.Checks) == 0 {
		return
	}

	schedules := map[string]*sdk.ScalingPolicySchedule{}
	for _, c := range sp.Checks {
		schedules[c.Name] = c.Schedule
	}

	sp.Checks = make([]*sdk.ScalingPolicyCheck, 0, len(tp.Checks))
	for _, c := range tp.Checks {
		if c == nil {
			continue
		}
		// A built-in metric is queried by name from the nomad-apm source,
		// which the runtime serves from the usage pushed by clients.
		source, query := c.Source, c.Query
		if c.Metric != "" {
			query = c.Metric
			if source == "" {
				source = plugins.InternalAPMNomad
			}
		}
		sp.Checks = append(sp.Checks, &sdk.ScalingPolicyCheck{
			Name:              c.Name,
			Group:             c.Group,
			Source:            source,
			Query:             query,
			QueryWindow:       c.QueryWindow,
			QueryWindowOffset: c.QueryWindowOffset,
			QueryInstant:      c.QueryInstant,
			QueryMaxAge:       c.QueryMaxAge,
			MetricScope:       c.MetricScope,
			OnError:           c.OnError,
			Schedule:          schedules[c.Name],
			Strategy: &sdk.ScalingPolicyStrategy{
				Name:   c.Strategy,
				Config: strategyConfig(cfg.StrategyDriver(c.Strategy), c.StrategyConfig),
			},
		})
	}
}
