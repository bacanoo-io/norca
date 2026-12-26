// Copyright IBM Corp. 2020, 2026
// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Ported from Nomad Autoscaler v0.6.0 policy/policy.go and the
// canonicalization part of policy/nomad/source.go. Modified: node pool
// (cluster) handling and the gRPC timeout of target plugins were dropped,
// since the built-in autoscaler only scales task groups through the internal
// Job.Scale path.

package autoscaler

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/apm/nomadapm"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	multierror "github.com/hashicorp/go-multierror"
)

// DefaultQueryWindow is the value used if `query_window` is not specified in
// a policy check.
const DefaultQueryWindow = time.Minute

const thresholdWithinBoundsTriggerConfigKey = "within_bounds_trigger"

// onePointSource tells whether a query of the source gives one data point
// whatever its window, and why; "" for a source that gives a series, or that
// is not known to give one point. nomadAPMs are the names of the nomad-apm
// sources, an empty source is the default one.
//
// It is the only place that knows: the admission refuses by it what a
// threshold check can never meet, and the run takes its default from it.
func onePointSource(source string, isInstant bool, nomadAPMs []string) string {
	if source == "" {
		source = plugins.InternalAPMNomad
	}
	switch {
	case source == plugins.InternalAPMNorca || slices.Contains(nomadAPMs, source):
		return fmt.Sprintf("the source %q gives one data point for the whole query window", source)
	case isInstant:
		return fmt.Sprintf("a query of the source %q with query_window = %q gives one data point", source, "instant")
	}
	return ""
}

// checkFaultError is the error of a check with a setting that does not fit its
// source: it can never give a result.
type checkFaultError struct{ msg string }

func (e *checkFaultError) Error() string { return e.msg }

// checkMetricScope returns a checkFaultError when a check has a metric_scope
// although its source knows what the value is about. It is known for the
// capacity of the cluster and for the built-in metrics, but not for a value
// the application reports, which may be a load of the instance as well as a
// latency. query is the metric or the query as the policy wrote it.
func checkMetricScope(scope, source, query string, nomadAPMs []string) error {
	if scope == "" {
		return nil
	}
	fault := func(format string, args ...any) error {
		return &checkFaultError{`"metric_scope" must be left out: ` + fmt.Sprintf(format, args...)}
	}
	if query == "" {
		return fault("the check reads no value")
	}
	if source == plugins.InternalAPMNorca {
		return fault("the scope of the source %q is known", source)
	}
	if source != "" && !slices.Contains(nomadAPMs, source) {
		return nil
	}
	expr, _, suffixed, err := SplitGroupSuffix(query)
	if err != nil {
		// Reported as an invalid metric or query.
		return nil
	}
	if ref, ok := parseMetricName(expr); !ok || ref.kind != metricApp {
		return fault("the scope of %q is known", query)
	}
	if suffixed {
		return fault("the value of a named group is always used as measured")
	}
	return nil
}

// checkStrategyKeys returns a checkFaultError when metric_scope or query_max_age
// is among the parameters of the strategy of a check, where nothing reads it.
func checkStrategyKeys(strategy string, config map[string]string) error {
	for _, key := range []string{keyMetricScope, keyQueryMaxAge} {
		if _, ok := config[key]; ok {
			return &checkFaultError{fmt.Sprintf("%q is a key of the check, not of its strategy %q", key, strategy)}
		}
	}
	return nil
}

// checkWithinBoundsTrigger returns a checkFaultError when the parameters of a
// threshold check ask for more data points within the bounds than its source
// gives. A trigger that is no number of 1 or more is left to the strategy.
func checkWithinBoundsTrigger(config map[string]string, source string, isInstant bool, nomadAPMs []string) error {
	trigger, err := strconv.ParseInt(config[thresholdWithinBoundsTriggerConfigKey], 10, 64)
	if err != nil || trigger <= 1 {
		return nil
	}
	reason := onePointSource(source, isInstant, nomadAPMs)
	if reason == "" {
		return nil
	}
	return &checkFaultError{fmt.Sprintf("%q must be 1 or left out, found %d: %s",
		thresholdWithinBoundsTriggerConfigKey, trigger, reason)}
}

// processor helps process policies and perform common actions on them when
// they are discovered from their source.
type processor struct {
	defaultCooldown           time.Duration
	minCooldown               time.Duration
	defaultEvaluationInterval time.Duration
	minEvaluationInterval     time.Duration
	nomadAPMs                 []string

	// strategyDriver returns the driver of a strategy name (Config.
	// StrategyDriver); nil takes the name for the driver.
	strategyDriver func(string) string
}

// canonicalizePolicy sets standardized values for missing fields.
func (pr *processor) canonicalizePolicy(p *sdk.ScalingPolicy) {
	if p == nil {
		return
	}

	// Assume a policy coming from Nomad without a type is a horizontal policy.
	if p.Type == "" {
		p.Type = sdk.ScalingPolicyTypeHorizontal
	}

	// Apply the cooldown and evaluation interval defaults if the operator did
	// not pass any values.
	pr.applyPolicyDefaults(p)

	// Set default values for Target.
	if p.Target == nil {
		p.Target = &sdk.ScalingPolicyTarget{}
	}

	if p.Target.Config == nil {
		p.Target.Config = make(map[string]string)
	}

	if p.Target.Name == "" {
		p.Target.Name = plugins.InternalTargetNomad
	}

	for _, c := range p.Checks {
		// Set default values for Strategy.
		if c.Strategy == nil {
			c.Strategy = &sdk.ScalingPolicyStrategy{}
		}

		if c.Strategy.Config == nil {
			c.Strategy.Config = make(map[string]string)
		}

		pr.canonicalizeCheck(c, p.Target)
	}
}

// applyPolicyDefaults applies the config defaults to the policy where the
// operator does not supply the parameter.
func (pr *processor) applyPolicyDefaults(p *sdk.ScalingPolicy) {
	if p.Cooldown == 0 {
		p.Cooldown = pr.defaultCooldown
	}

	if p.CooldownOnScaleUp == 0 {
		p.CooldownOnScaleUp = p.Cooldown
		// A node takes longer to join, and to be seen in the gauges.
		if !strings.HasPrefix(p.ID, nodeGroupPolicyPrefix) {
			p.CooldownOnScaleUp = min(p.Cooldown, max(DefaultCooldownOnScaleUp, pr.minCooldown))
		}
	}

	if p.EvaluationInterval == 0 {
		p.EvaluationInterval = pr.defaultEvaluationInterval
	}

	// The server enforces a lower bound on the evaluation interval to protect
	// the leader.
	if p.EvaluationInterval < pr.minEvaluationInterval {
		p.EvaluationInterval = pr.minEvaluationInterval
	}

	for i := 0; i < len(p.Checks); i++ {
		c := p.Checks[i]
		if c.QueryWindow == 0 {
			c.QueryWindow = DefaultQueryWindow
		}
	}
}

// validatePolicy performs validation of the policy document returning a list
// of errors found, if any.
func (pr *processor) validatePolicy(p *sdk.ScalingPolicy) error {

	var mErr *multierror.Error

	if p.ID == "" {
		mErr = multierror.Append(mErr, errors.New("policy ID is empty"))
	}
	if p.Min < 0 {
		mErr = multierror.Append(mErr, errors.New("policy Min can't be negative"))
	}
	if p.Max < 0 {
		mErr = multierror.Append(mErr, errors.New("policy Max can't be negative"))
	}
	if p.Min > p.Max {
		mErr = multierror.Append(mErr, errors.New("policy Min must not be greater Max"))
	}

	// The built-in autoscaler executes scaling actions through the internal
	// Job.Scale path, so only the Nomad target is supported.
	if p.Target != nil && p.Target.Name != plugins.InternalTargetNomad {
		mErr = multierror.Append(mErr, fmt.Errorf(
			"target %q is not supported by the built-in autoscaler", p.Target.Name))
	}

	return mErr.ErrorOrNil()
}

// canonicalizeCheck sets standardised values on fields.
func (pr *processor) canonicalizeCheck(c *sdk.ScalingPolicyCheck, t *sdk.ScalingPolicyTarget) {

	// Operators can omit the check query source which defaults to the Nomad
	// APM.
	if c.Source == "" {
		c.Source = plugins.InternalAPMNomad
	}
	// The default trigger of the threshold strategy asks for several data
	// points; one is all that some sources give.
	if pr.driverOf(c.Strategy.Name) == plugins.InternalStrategyThreshold &&
		c.Strategy.Config[thresholdWithinBoundsTriggerConfigKey] == "" &&
		onePointSource(c.Source, c.QueryInstant, pr.nomadAPMs) != "" {
		c.Strategy.Config[thresholdWithinBoundsTriggerConfigKey] = "1"
	}
	pr.canonicalizeAPMQuery(c, t)
}

// canonicalizeAPMQuery takes a short styled Nomad APM check query and creates
// its fully hydrated internal representation. This is required by the Nomad
// APM if it is being used as the source. The function can be called without
// any validation on the check.
func (pr *processor) canonicalizeAPMQuery(c *sdk.ScalingPolicyCheck, t *sdk.ScalingPolicyTarget) {

	// Catch nils so this function is safe to call without any prior checks.
	if c == nil || t == nil {
		return
	}

	// If the query source is not a Nomad APM, we do not have any additional
	// work to perform. The APM canonicalization is specific to the Nomad APM.
	if !pr.isNomadAPMQuery(c.Source) {
		return
	}

	// If the query already contains a slash it is in full internal form and
	// does not need further processing.
	if !isShortQuery(c.Query) {
		return
	}

	// If the target is a Nomad job task group, format the query in the
	// expected manner.
	if t.IsJobTaskGroupTarget() {
		c.Query = fmt.Sprintf(
			"%s_%s/%s/%s@%s",
			nomadapm.QueryTypeTaskGroup,
			c.Query,
			t.Config[sdk.TargetConfigKeyTaskGroup],
			t.Config[sdk.TargetConfigKeyJob],
			t.Config[sdk.TargetConfigKeyNamespace],
		)
	}
}

// isNomadAPMQuery helps identify whether the policy query is aligned with a
// configured Nomad APM source.
func (pr *processor) isNomadAPMQuery(source string) bool {
	for _, name := range pr.nomadAPMs {
		if source == name {
			return true
		}
	}
	return false
}

// isShortQuery detects if a query is in the <type>_<op>_<metric> format which
// is required by the Nomad APM.
func isShortQuery(q string) bool {
	opMetric := strings.SplitN(q, "_", 2)
	hasSlash := strings.Contains(q, "/")
	return len(opMetric) == 2 && !hasSlash
}

// driverOf returns the driver of a strategy name.
func (pr *processor) driverOf(name string) string {
	if pr.strategyDriver == nil {
		return name
	}
	return pr.strategyDriver(name)
}
