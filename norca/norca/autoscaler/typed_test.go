// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"maps"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// updatePolicy changes the scaling policy of the harness job.
func (h *harness) updatePolicy(fn func(p *structs.ScalingPolicy)) {
	job := h.job.Copy()
	fn(job.TaskGroups[0].Scaling)
	h.index++
	must.NoError(h.t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, job))
	h.job = job
	h.sync()
}

// typedTargetValue is a typed policy with one target-value check on the
// fake APM.
func typedTargetValue(p *structs.ScalingPolicy) {
	p.Policy = nil
	p.EvaluationInterval = 10 * time.Second
	p.Cooldown = time.Minute
	p.Checks = []*structs.ScalingCheck{{
		Name:           "cpu",
		Source:         "fake",
		Query:          "cpu",
		Strategy:       "target-value",
		StrategyConfig: map[string]string{"target": "50"},
	}}
}

// eventRecorder records the published Scaling events.
type eventRecorder struct {
	l      sync.Mutex
	events []recordedEvent
}

type recordedEvent struct {
	typ string
	ev  *structs.ScalingDecisionEvent
}

func (r *eventRecorder) publish(typ string, ev *structs.ScalingDecisionEvent) {
	r.l.Lock()
	defer r.l.Unlock()
	r.events = append(r.events, recordedEvent{typ, ev})
}

func (r *eventRecorder) list() []recordedEvent {
	r.l.Lock()
	defer r.l.Unlock()
	return append([]recordedEvent(nil), r.events...)
}

func newEventHarness(t *testing.T) (*harness, *eventRecorder) {
	rec := &eventRecorder{}
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	h.deps.PublishEvent = rec.publish
	h.newRunner()
	return h, rec
}

func TestAutoscaler_TypedPolicy(t *testing.T) {
	ci.Parallel(t)
	h, rec := newEventHarness(t)
	h.updatePolicy(typedTargetValue)

	must.NoError(t, h.evaluate())
	reqs := h.scaler.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(4), *reqs[0].Count)

	// The decision is published on the Scaling topic.
	events := rec.list()
	must.Len(t, 1, events)
	must.Eq(t, structs.TypeScalingDecision, events[0].typ)
	ev := events[0].ev
	must.Eq(t, h.job.ID, ev.JobID)
	must.Eq(t, "web", ev.Group)
	must.Eq(t, h.policyID(), ev.PolicyID)
	must.Eq(t, int64(2), ev.PreviousCount)
	must.Eq(t, int64(4), ev.Count)
	must.Eq(t, "up", ev.Direction)
	must.Eq(t, "cpu", ev.Check)
	must.NotEq(t, "", ev.Reason)
}

func TestAutoscaler_TypedMetricCheck(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	h.updatePolicy(func(p *structs.ScalingPolicy) {
		p.Policy = map[string]interface{}{
			"check": []interface{}{map[string]interface{}{"cpu": []interface{}{map[string]interface{}{
				"metric":   "norca.cpu",
				"strategy": "target-value",
				"target":   70,
			}}}},
		}
		must.NoError(t, p.FillTypedPolicy())
	})

	// The built-in metric is queried by name from the nomad-apm source.
	c := h.runner.handles[h.policyID()].compiled.policy.Checks[0]
	must.Eq(t, "nomad-apm", c.Source)
	must.Eq(t, MetricCPU, c.Query)
	must.Eq(t, map[string]string{"target": "70"}, c.Strategy.Config)
}

func TestAutoscaler_LegacyDocumentFilledAtRuntime(t *testing.T) {
	ci.Parallel(t)

	// Policies stored before the typed policy existed only have the
	// document; the runtime derives the typed policy itself.
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(map[string]interface{}{
		"scale_during_deployment": "up_only",
	}), nil)
	c := h.runner.handles[h.policyID()].compiled
	must.NotNil(t, c)
	must.Eq(t, structs.ScaleDuringDeploymentUpOnly, c.scaleDuringDeployment)
	must.Eq(t, time.Minute, c.policy.Cooldown)
}

// startDeployment records an active deployment of the harness job.
func (h *harness) startDeployment(canaries bool) {
	d := structs.NewDeployment(h.job, 50)
	d.TaskGroups = map[string]*structs.DeploymentState{"web": {DesiredTotal: 2}}
	if canaries {
		d.TaskGroups["web"].DesiredCanaries = 1
	}
	h.index++
	must.NoError(h.t, h.store.UpsertDeployment(h.index, d))
}

func TestAutoscaler_NoScalingDuringDeployment(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(map[string]interface{}{
		"scale_during_deployment": "never",
	}), nil)
	h.startDeployment(false)

	must.NoError(t, h.evaluate())
	must.Len(t, 0, h.scaler.requests())
	must.Eq(t, HoldDeployment, h.runner.status.get(h.policyID()).HoldReason)
}

// During a deployment a policy scales up and not down: by default, and when
// it says so.
func TestAutoscaler_ScaleUpOnlyDuringDeployment(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name   string
		policy map[string]interface{}
	}{
		{name: "by default"},
		{name: "up_only", policy: map[string]interface{}{"scale_during_deployment": "up_only"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(tt.policy), nil)
			h.startDeployment(false)

			// Scaling up is allowed.
			must.NoError(t, h.evaluate())
			must.Len(t, 1, h.scaler.requests())

			// Scaling down is not.
			h.clock.Advance(2 * time.Minute)
			h.apm.value = 1
			must.NoError(t, h.evaluate())
			must.Len(t, 1, h.scaler.requests())
			must.Eq(t, HoldDeployment, h.runner.status.get(h.policyID()).HoldReason)
		})
	}
}

func TestScaleDuringDeployment(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name     string
		policy   *structs.ScalingPolicy
		isOwn    bool
		expected string
	}{
		{name: "the built-in autoscaler scales up by default", policy: &structs.ScalingPolicy{}, isOwn: true,
			expected: structs.ScaleDuringDeploymentUpOnly},
		{name: "nobody else does", policy: &structs.ScalingPolicy{}, expected: structs.ScaleDuringDeploymentNever},
		{name: "a nil policy sets nothing", isOwn: true, expected: structs.ScaleDuringDeploymentUpOnly},
		{name: "never holds the built-in autoscaler",
			policy: &structs.ScalingPolicy{ScaleDuringDeployment: structs.ScaleDuringDeploymentNever}, isOwn: true,
			expected: structs.ScaleDuringDeploymentNever},
		{name: "up_only is for everyone",
			policy:   &structs.ScalingPolicy{ScaleDuringDeployment: structs.ScaleDuringDeploymentUpOnly},
			expected: structs.ScaleDuringDeploymentUpOnly},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.expected, ScaleDuringDeployment(tt.policy, tt.isOwn))
		})
	}
}

func TestAutoscaler_NoScalingWithUnpromotedCanary(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(map[string]interface{}{
		"scale_during_deployment": "up_only",
	}), nil)
	h.startDeployment(true)

	must.NoError(t, h.evaluate())
	must.Len(t, 0, h.scaler.requests())
}

// setQuota attaches a quota with an allocation limit to the default
// namespace.
func (h *harness) setQuota(allocs int) {
	h.index++
	must.NoError(h.t, h.store.UpsertQuotaSpecs(structs.MsgTypeTestSetup, h.index, []*structs.QuotaSpec{{
		Name: "q",
		Limits: []*structs.QuotaLimit{{
			Region:      "global",
			RegionLimit: &structs.Resources{},
			Allocations: pointer.Of(allocs),
		}},
	}}))
	h.index++
	must.NoError(h.t, h.store.UpsertNamespaces(h.index, []*structs.Namespace{{
		Name:  structs.DefaultNamespace,
		Quota: "q",
	}}))
}

func TestAutoscaler_ScaleUpCappedAtQuota(t *testing.T) {
	ci.Parallel(t)
	h, rec := newEventHarness(t)

	// 2 running allocations, room for one more.
	h.setQuota(3)
	rem, err := h.store.QuotaRemainingForNamespace(nil, structs.DefaultNamespace)
	must.NoError(t, err)
	must.NotNil(t, rem)

	must.NoError(t, h.evaluate())
	reqs := h.scaler.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(3), *reqs[0].Count)
	must.StrContains(t, reqs[0].Message, `by quota "q"`)

	events := rec.list()
	must.Len(t, 2, events)
	must.Eq(t, structs.TypeScalingQuotaCapped, events[0].typ)
	must.Eq(t, int64(4), events[0].ev.DesiredCount)
	must.Eq(t, int64(3), events[0].ev.Count)
	must.Eq(t, "q", events[0].ev.Quota)
	must.Eq(t, structs.TypeScalingDecision, events[1].typ)
	must.Eq(t, int64(3), events[1].ev.Count)
}

// A group that reserves cores counts against the CPU limit with the MHz of
// the cores: the ceiling of the autoscaler takes them from the nodes.
func TestAutoscaler_ScaleUpCappedAtQuota_ReservedCores(t *testing.T) {
	ci.Parallel(t)
	h, _ := newEventHarness(t)

	node := mock.Node()
	node.NodeResources.Cpu.TotalCpuCores = 4
	h.index++
	must.NoError(t, h.store.UpsertNode(structs.MsgTypeTestSetup, h.index, node))
	perCore := node.NodeResources.Cpu.SharesPerCore()
	must.Positive(t, perCore)

	// The tasks of the group reserve one core each.
	job := h.job.Copy()
	for _, task := range job.TaskGroups[0].Tasks {
		task.Resources.CPU = 0
		task.Resources.Cores = 1
	}
	cores := int64(len(job.TaskGroups[0].Tasks))
	h.index++
	must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, job))

	// A CPU limit with room for the cores of one more allocation above what
	// the two running allocations use.
	setLimit := func(cpu int) *structs.QuotaRemaining {
		h.index++
		must.NoError(t, h.store.UpsertQuotaSpecs(structs.MsgTypeTestSetup, h.index, []*structs.QuotaSpec{{
			Name:   "q",
			Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: cpu}}},
		}}))
		h.index++
		must.NoError(t, h.store.UpsertNamespaces(h.index, []*structs.Namespace{{
			Name: structs.DefaultNamespace, Quota: "q",
		}}))
		rem, err := h.store.QuotaRemainingForNamespace(nil, structs.DefaultNamespace)
		must.NoError(t, err)
		must.NotNil(t, rem)
		return rem
	}
	const large = 1_000_000
	used := large - int(*setLimit(large).CPU)
	setLimit(used + int(cores*perCore))

	// The policy asks for 4, the quota has room for one more than the 2
	// that run.
	must.NoError(t, h.evaluate())
	reqs := h.scaler.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(3), *reqs[0].Count)
	must.StrContains(t, reqs[0].Message, `by quota "q"`)
}

// A quota that allows as many allocations as an int64 holds does not limit a
// scale up: the ceiling, the desired count plus the room, does not wrap below
// zero. 3 are desired and 2 exist.
func TestAutoscaler_ScaleUpWithHugeQuota(t *testing.T) {
	ci.Parallel(t)
	for _, allocs := range []int{math.MaxInt, math.MaxInt - 1, 1 << 62} {
		h, _ := newEventHarness(t)
		h.setQuota(allocs)

		action := &sdk.ScalingAction{Count: 10}
		ok, err := h.runner.capAtQuota(h.store, h.runner.handles[h.policyID()].compiled,
			&targetState{desired: 3, job: h.job, group: h.job.TaskGroups[0]}, action, "cpu", h.clock.Now())
		must.NoError(t, err)
		must.True(t, ok)
		must.Eq(t, 10, action.Count)
	}
}

func TestAutoscaler_QuotaExhausted(t *testing.T) {
	ci.Parallel(t)
	h, rec := newEventHarness(t)
	h.setQuota(2)

	must.NoError(t, h.evaluate())
	must.Len(t, 0, h.scaler.requests())
	events := rec.list()
	must.Len(t, 1, events)
	must.Eq(t, structs.TypeScalingQuotaCapped, events[0].typ)

	// It is not told at each evaluation, but when the ceiling changes and once
	// an hour.
	evaluate := func(during time.Duration) {
		for end := h.clock.Now().Add(during); h.clock.Now().Before(end); h.clock.Advance(10 * time.Second) {
			must.NoError(t, h.evaluate())
		}
	}
	capped := func() (n int) {
		for _, e := range rec.list() {
			if e.typ == structs.TypeScalingQuotaCapped {
				n++
			}
		}
		return n
	}
	evaluate(50 * time.Minute)
	must.Eq(t, 1, capped())
	evaluate(50 * time.Minute)
	must.Eq(t, 2, capped())
	must.SliceEmpty(t, h.scaler.requests())
	h.setQuota(3)
	must.NoError(t, h.evaluate())
	must.Eq(t, 3, capped())
}

func TestValidatePolicy(t *testing.T) {
	ci.Parallel(t)

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.APMs = []*PluginConfig{{Name: "prometheus", Driver: "prometheus"}}
	cfg.Strategies = []*PluginConfig{{Name: "pid", Driver: "pid-plugin"}}

	valid := func() *structs.ScalingPolicy {
		return &structs.ScalingPolicy{
			Type:               structs.ScalingPolicyTypeHorizontal,
			Engine:             structs.ScalingPolicyEngineBuiltin,
			Min:                1,
			Max:                10,
			EvaluationInterval: 30 * time.Second,
			Cooldown:           2 * time.Minute,
			OnCheckError:       "ignore",
			Checks: []*structs.ScalingCheck{
				{Name: "cpu", Metric: "norca.cpu", Strategy: "target-value",
					StrategyConfig: map[string]string{"target": "70"}},
				{Name: "latency", Source: "prometheus", Query: "q", Strategy: "threshold",
					StrategyConfig: map[string]string{"upper": "0.3", "delta": "1"}},
				{Name: "fixed", Strategy: "fixed-value", StrategyConfig: map[string]string{"value": "3"}},
				{Name: "ext", Query: "q", Strategy: "pid"},
			},
		}
	}
	must.NoError(t, ValidatePolicy(valid(), cfg))

	// A policy without a check only bounds the count: it is not validated
	// as a policy of the builtin engine.
	boundsOnly := valid()
	boundsOnly.Checks = nil
	boundsOnly.OnCheckError = "maybe"
	must.NoError(t, ValidatePolicy(boundsOnly, cfg))

	cases := []struct {
		name string
		fn   func(p *structs.ScalingPolicy)
		err  string
	}{
		{"no checks on a node group", func(p *structs.ScalingPolicy) {
			p.Checks = nil
			p.Target = map[string]string{structs.ScalingTargetNodeGroup: "workers"}
		}, "at least one check"},
		{"interval too low", func(p *structs.ScalingPolicy) { p.EvaluationInterval = time.Second },
			"evaluation_interval must be at least 10s"},
		{"cooldown too low", func(p *structs.ScalingPolicy) { p.CooldownOnScaleUp = time.Second },
			"cooldown_on_scale_up must be at least 10s"},
		{"on_check_error", func(p *structs.ScalingPolicy) { p.OnCheckError = "maybe" }, "on_check_error"},
		{"scale_during_deployment", func(p *structs.ScalingPolicy) { p.ScaleDuringDeployment = "always" },
			"scale_during_deployment"},
		{"unknown strategy", func(p *structs.ScalingPolicy) { p.Checks[0].Strategy = "magic" },
			`unknown strategy "magic"`},
		{"missing strategy", func(p *structs.ScalingPolicy) { p.Checks[0].Strategy = "" }, "missing strategy"},
		{"missing target", func(p *structs.ScalingPolicy) { p.Checks[0].StrategyConfig = nil },
			"missing required field `target`"},
		{"threshold bounds", func(p *structs.ScalingPolicy) { p.Checks[1].StrategyConfig = map[string]string{"delta": "1"} },
			"must have either"},
		{"fixed value", func(p *structs.ScalingPolicy) { p.Checks[2].StrategyConfig["value"] = "x" },
			"is not an integer"},
		{"unknown source", func(p *structs.ScalingPolicy) { p.Checks[1].Source = "datadog" },
			`unknown source "datadog"`},
		{"unknown metric", func(p *structs.ScalingPolicy) { p.Checks[0].Metric = "nomad.gpu" },
			"metric must be one of"},
		{"metric and query", func(p *structs.ScalingPolicy) { p.Checks[0].Query = "q" },
			"only one of metric and query"},
		{"metric source", func(p *structs.ScalingPolicy) { p.Checks[0].Source = "prometheus" },
			"requires the nomad-apm source"},
		{"no query", func(p *structs.ScalingPolicy) { p.Checks[1].Query = "" }, "requires a query or a metric"},
		{"duplicate check", func(p *structs.ScalingPolicy) { p.Checks[1].Name = "cpu" }, `duplicate check "cpu"`},
		{"instant threshold", func(p *structs.ScalingPolicy) {
			p.Checks[1].QueryInstant = true
			p.Checks[1].StrategyConfig["within_bounds_trigger"] = "2"
		}, "within_bounds_trigger"},
		{"check on_error", func(p *structs.ScalingPolicy) { p.Checks[1].OnError = "x" }, "on_error"},
		{"task policy", func(p *structs.ScalingPolicy) {
			p.Target = map[string]string{structs.ScalingTargetTask: "t"}
		}, "task scaling policies"},
		{"document error", func(p *structs.ScalingPolicy) {
			*p = structs.ScalingPolicy{Policy: map[string]interface{}{
				"cooldown": "soon",
				"check": []interface{}{map[string]interface{}{"cpu": []interface{}{map[string]interface{}{
					"metric": "norca.cpu", "strategy": "target-value", "target": 70,
				}}}},
			}}
			_ = p.FillTypedPolicy()
		}, "policy.cooldown"},
		{"bad schedule", func(p *structs.ScalingPolicy) {
			p.Policy = map[string]interface{}{"schedule": []interface{}{map[string]interface{}{"start": "nonsense"}}}
		}, "policy.schedule"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := valid()
			tc.fn(p)
			must.ErrorContains(t, ValidatePolicy(p, cfg), tc.err)
		})
	}

	// The lower bounds come from the configuration.
	p := valid()
	p.EvaluationInterval = 5 * time.Second
	cfg.MinEvalInterval = time.Second
	must.NoError(t, ValidatePolicy(p, cfg))
}

// A threshold check on a source that gives one data point acts on one: more
// can never be asked for, and nothing need be said.
func TestValidatePolicy_WithinBoundsTrigger(t *testing.T) {
	ci.Parallel(t)

	cfg := DefaultConfig()
	cfg.APMs = []*PluginConfig{
		{Name: "prometheus", Driver: "prometheus"},
		{Name: "usage", Driver: plugins.InternalAPMNomad},
	}
	cfg.Strategies = []*PluginConfig{{Name: "tiers", Driver: plugins.InternalStrategyThreshold}}

	onePoint := []struct {
		name   string
		check  structs.ScalingCheck
		reason string
	}{
		{"built-in metric", structs.ScalingCheck{Metric: "norca.cpu"}, `the source "nomad-apm" gives one data point`},
		{"application value", structs.ScalingCheck{Metric: "app.sessions"}, `the source "nomad-apm" gives one data point`},
		{"reported value", structs.ScalingCheck{Metric: "reported.queue"}, `the source "nomad-apm" gives one data point`},
		{"query of the default source", structs.ScalingCheck{Query: "avg_cpu-allocated"}, `the source "nomad-apm" gives one data point`},
		{"block of the nomad-apm driver", structs.ScalingCheck{Source: "usage", Query: "avg_cpu-allocated"}, `the source "usage" gives one data point`},
		{"cluster capacity", structs.ScalingCheck{Source: "norca", Query: "cluster.cpu_allocated"}, `the source "norca" gives one data point`},
		{"instant query", structs.ScalingCheck{Source: "prometheus", Query: "q", QueryInstant: true}, `query_window = "instant"`},
	}
	policy := func(check structs.ScalingCheck, strategy, trigger string) *structs.ScalingPolicy {
		check.Name, check.Strategy = "high", strategy
		check.StrategyConfig = map[string]string{"lower_bound": "70", "delta": "1"}
		if trigger != "" {
			check.StrategyConfig["within_bounds_trigger"] = trigger
		}
		return &structs.ScalingPolicy{Min: 1, Max: 10, Checks: []*structs.ScalingCheck{&check}}
	}
	for _, tt := range onePoint {
		t.Run(tt.name, func(t *testing.T) {
			for _, strategy := range []string{plugins.InternalStrategyThreshold, "tiers"} {
				must.NoError(t, ValidatePolicy(policy(tt.check, strategy, ""), cfg))
				must.NoError(t, ValidatePolicy(policy(tt.check, strategy, "1"), cfg))
				for _, trigger := range []string{"2", "5"} {
					err := ValidatePolicy(policy(tt.check, strategy, trigger), cfg)
					must.ErrorContains(t, err, "check[high]")
					must.ErrorContains(t, err, `"within_bounds_trigger" must be 1 or left out, found `+trigger)
					must.ErrorContains(t, err, tt.reason)
				}
			}
			// What is no number of 1 or more is told once, by the strategy.
			for _, trigger := range []string{"0", "many"} {
				err := ValidatePolicy(policy(tt.check, plugins.InternalStrategyThreshold, trigger), cfg)
				must.ErrorContains(t, err, `invalid value for "within_bounds_trigger"`)
				must.StrNotContains(t, err.Error(), "must be 1 or left out")
			}
		})
	}

	// A series may give any number, and another strategy has no such key.
	series := structs.ScalingCheck{Source: "prometheus", Query: "q"}
	for _, trigger := range []string{"", "1", "5", "60"} {
		must.NoError(t, ValidatePolicy(policy(series, plugins.InternalStrategyThreshold, trigger), cfg))
	}
	// The policy that was sent is not changed: what was left out stays so.
	p := policy(onePoint[0].check, plugins.InternalStrategyThreshold, "")
	must.NoError(t, ValidatePolicy(p, cfg))
	must.MapNotContainsKey(t, p.Checks[0].StrategyConfig, "within_bounds_trigger")
}

// query_max_age is at least 3 evaluation intervals, and a key of the check.
func TestValidatePolicy_QueryMaxAge(t *testing.T) {
	ci.Parallel(t)
	cfg := DefaultConfig()
	cfg.APMs = []*PluginConfig{{Name: "prometheus", Driver: "prometheus"}}
	policy := func(interval, age time.Duration, params map[string]string) *structs.ScalingPolicy {
		config := map[string]string{"target": "50"}
		maps.Copy(config, params)
		return &structs.ScalingPolicy{Min: 1, Max: 10, EvaluationInterval: interval, Checks: []*structs.ScalingCheck{{
			Name: "c", Source: "prometheus", Query: "q", QueryMaxAge: age,
			Strategy: plugins.InternalStrategyTargetValue, StrategyConfig: config}}}
	}
	must.NoError(t, ValidatePolicy(policy(0, 0, nil), cfg))
	must.NoError(t, ValidatePolicy(policy(0, 30*time.Second, nil), cfg))
	must.NoError(t, ValidatePolicy(policy(time.Minute, 3*time.Minute, nil), cfg))
	must.ErrorContains(t, ValidatePolicy(policy(0, 29*time.Second, nil), cfg),
		"check[c].query_max_age must be at least 3 evaluation intervals (30s), found 29s")
	must.ErrorContains(t, ValidatePolicy(policy(time.Minute, 2*time.Minute, nil), cfg), "(3m0s), found 2m0s")
	must.ErrorContains(t, ValidatePolicy(policy(0, -time.Second, nil), cfg), "check[c].query_max_age must not be negative")
	must.ErrorContains(t, ValidatePolicy(policy(0, 0, map[string]string{"query_max_age": "5m"}), cfg),
		`"query_max_age" is a key of the check, not of its strategy "target-value"`)
}

// metric_scope is for a value whose source cannot know what it is about: a
// value of another source, and one the application reports. The other built-in
// metrics know it, and refuse the key.
func TestValidatePolicy_MetricScope(t *testing.T) {
	ci.Parallel(t)

	cfg := DefaultConfig()
	cfg.APMs = []*PluginConfig{
		{Name: "prometheus", Driver: "prometheus"},
		{Name: "usage", Driver: plugins.InternalAPMNomad},
	}
	validate := func(check structs.ScalingCheck, scope string) error {
		check.Name, check.MetricScope, check.Strategy = "c", scope, plugins.InternalStrategyTargetValue
		check.StrategyConfig = map[string]string{"target": "50"}
		return ValidatePolicy(&structs.ScalingPolicy{Min: 1, Max: 10, Checks: []*structs.ScalingCheck{&check}}, cfg)
	}

	for _, tt := range []struct {
		name  string
		check structs.ScalingCheck
		// reason is why the key is refused; empty when it is accepted.
		reason string
	}{
		{"another source", structs.ScalingCheck{Source: "prometheus", Query: "q"}, ""},
		{"application value", structs.ScalingCheck{Metric: "app.latency"}, ""},
		{"application value of the group", structs.ScalingCheck{Metric: "group.app.latency"}, ""},
		{"application value as a query", structs.ScalingCheck{Source: "usage", Query: "app.latency"}, ""},
		{"application value of another group", structs.ScalingCheck{Metric: "app.latency/web/shop@default"},
			`the value of a named group is always used as measured`},
		{"built-in metric", structs.ScalingCheck{Metric: "norca.cpu"}, `"norca.cpu" is known`},
		{"built-in metric with its source", structs.ScalingCheck{Source: "usage", Metric: "group.memory"}, `"group.memory" is known`},
		{"count of the group", structs.ScalingCheck{Metric: "group.allocs_queued"}, `"group.allocs_queued" is known`},
		{"reported value", structs.ScalingCheck{Metric: "reported.queue"}, `"reported.queue" is known`},
		{"query of the usage", structs.ScalingCheck{Query: "sum_cpu-allocated"}, `"sum_cpu-allocated" is known`},
		{"cluster capacity", structs.ScalingCheck{Source: "norca", Query: "cluster.cpu_allocated"}, `the source "norca"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			must.NoError(t, validate(tt.check, ""))
			for _, scope := range []string{structs.ScalingMetricScopeInstance, structs.ScalingMetricScopeGroup} {
				err := validate(tt.check, scope)
				if tt.reason == "" {
					must.NoError(t, err)
					continue
				}
				must.ErrorContains(t, err, `check[c]: "metric_scope" must be left out`)
				must.ErrorContains(t, err, tt.reason)
			}
			must.ErrorContains(t, validate(tt.check, "total"), `check[c].metric_scope must be "instance" or "group", found "total"`)
		})
	}

	fixed := &structs.ScalingPolicy{Min: 1, Max: 10, Checks: []*structs.ScalingCheck{{
		Name: "c", MetricScope: "group", Strategy: plugins.InternalStrategyFixedValue,
		StrategyConfig: map[string]string{"value": "3"},
	}}}
	must.ErrorContains(t, ValidatePolicy(fixed, cfg), `"metric_scope" must be left out: the check reads no value`)

	// The key in the block of the strategy would be left unread.
	const misplaced = `check[c]: "metric_scope" is a key of the check, not of its strategy "threshold"`
	config := map[string]string{"lower_bound": "1", "delta": "1", "metric_scope": "group"}
	must.ErrorContains(t, ValidatePolicy(&structs.ScalingPolicy{Min: 1, Max: 10, Checks: []*structs.ScalingCheck{{
		Name: "c", Source: "prometheus", Query: "q", Strategy: plugins.InternalStrategyThreshold, StrategyConfig: config,
	}}}, cfg), misplaced)
	must.ErrorContains(t, ValidatePolicy(&structs.ScalingPolicy{Min: 1, Max: 10, Policy: aliasDoc(map[string]map[string]interface{}{
		"c": aliasCheck("prometheus", "q", plugins.InternalStrategyThreshold,
			map[string]interface{}{"lower_bound": 1, "delta": 1, "metric_scope": "group"}),
	})}, cfg), misplaced)
}
