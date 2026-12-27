// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// backlogDoc returns a policy document with one backlog check, one worker
// carrying 100, reading the given metric.
func backlogDoc(metric string) map[string]interface{} {
	return map[string]interface{}{
		"evaluation_interval": "10s",
		"cooldown":            "1m",
		"check": []interface{}{
			map[string]interface{}{
				"queue": []interface{}{
					map[string]interface{}{
						"metric": metric,
						"strategy": []interface{}{
							map[string]interface{}{
								"backlog": []interface{}{
									map[string]interface{}{"target": 100},
								},
							},
						},
					},
				},
			},
		},
	}
}

// valueSeen is a strategy that records the value it is asked about.
type valueSeen struct {
	value float64
	count int64
}

func (v *valueSeen) Run(eval *sdk.ScalingCheckEvaluation, count int64) (*sdk.ScalingCheckEvaluation, error) {
	v.value = eval.Metrics[len(eval.Metrics)-1].Value
	v.count = count
	eval.Action.Direction = sdk.ScaleDirectionNone
	return eval, nil
}

// A backlog is one number for the whole group: it is not divided by the
// instances that ran when it was measured. A backlog of 1000 of a source that
// is not the usage of the group is 1000 for a desired count of 4 with 2 running,
// not the 2000 that a value per instance would become.
func TestLoadCheckRunners_BacklogValueNotRestated(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	h.withUsage(time.Minute)
	host := h.runner.host
	host.apms["fake"] = h.apm
	seen := &valueSeen{}
	host.strategies[plugins.InternalStrategyBacklog] = seen
	h.apm.value = 1000

	groupTarget := &sdk.ScalingPolicyTarget{Config: map[string]string{
		sdk.TargetConfigKeyNamespace: "default",
		sdk.TargetConfigKeyJob:       "shop",
		sdk.TargetConfigKeyTaskGroup: "web",
	}}
	policy := &sdk.ScalingPolicy{
		Min: 0, Max: 50,
		Target: groupTarget,
		Checks: []*sdk.ScalingPolicyCheck{{
			Name:        "queue",
			Source:      "fake",
			Query:       "depth",
			QueryWindow: time.Minute,
			Strategy:    &sdk.ScalingPolicyStrategy{Name: plugins.InternalStrategyBacklog},
		}},
	}
	runners, err := h.runner.loadCheckRunners(policy, targetKey{}, nil, nil)
	must.NoError(t, err)
	must.Len(t, 1, runners)
	runner, ok := runners[0].(*checkRunner)
	must.True(t, ok)
	must.Eq(t, valueScopeUnknown, runner.scope)

	_, reading, err := runner.runCheckAndCapCount(context.Background(),
		population{desired: 4, running: 2}, newQueryMetricsCache())
	must.NoError(t, err)
	must.Eq(t, 1000.0, seen.value)
	must.Eq(t, int64(4), seen.count)
	must.Eq(t, 1000.0, reading.value)
}

// The group runs no instance when the backlog is reported: 1240 reported, one
// worker carries 100, 13 are asked for; the backlog is gone, none are.
func TestAutoscaler_BacklogZeroToNToZero(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, backlogDoc("reported.queue_depth"), nil)
	h.updatePolicy(func(p *structs.ScalingPolicy) { p.Min, p.Max = 0, 50 })
	c := h.withUsage(time.Minute)
	group := h.job.TaskGroups[0].Name
	report := func(v float64) {
		c.recordReported(h.clock.Now(), &structs.ReportedMetrics{
			Namespace: h.job.Namespace,
			Target:    structs.MetricsTarget{Job: h.job.ID, Group: group},
			Values:    map[string]float64{"queue_depth": v},
			At:        h.clock.Now(),
			Server:    "srv",
		})
	}

	// Nothing runs.
	h.setCount(0)
	allocs, err := h.store.AllocsByJob(nil, h.job.Namespace, h.job.ID, false)
	must.NoError(t, err)
	for _, a := range allocs {
		h.setClientStatus(a.ID, structs.AllocClientStatusComplete)
	}

	report(1240)
	must.NoError(t, h.evaluate())
	reqs := h.scaler.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(13), *reqs[0].Count)

	// The 13 workers start, the cooldown passes and the backlog is worked off.
	for range 13 {
		h.addAlloc(structs.AllocClientStatusRunning)
	}
	h.clock.Advance(2 * time.Minute)
	report(0)
	must.NoError(t, h.evaluate())
	reqs = h.scaler.requests()
	must.Len(t, 2, reqs)
	must.Eq(t, int64(0), *reqs[1].Count)
}

// A backlog check is refused at job submission when its options are wrong.
func TestValidatePolicy_BacklogConfig(t *testing.T) {
	ci.Parallel(t)

	cfg := DefaultConfig()
	cfg.Enabled = true
	policy := func(config map[string]string) *structs.ScalingPolicy {
		return &structs.ScalingPolicy{
			Type:               structs.ScalingPolicyTypeHorizontal,
			Engine:             structs.ScalingPolicyEngineBuiltin,
			Min:                0,
			Max:                10,
			EvaluationInterval: 30 * time.Second,
			Cooldown:           2 * time.Minute,
			OnCheckError:       "ignore",
			Checks: []*structs.ScalingCheck{{
				Name: "queue", Metric: "reported.queue_depth", Strategy: "backlog", StrategyConfig: config,
			}},
		}
	}
	must.NoError(t, ValidatePolicy(policy(map[string]string{"target": "100"}), cfg))
	must.ErrorContains(t, ValidatePolicy(policy(nil), cfg), "target")
	must.ErrorContains(t, ValidatePolicy(policy(map[string]string{"target": "0"}), cfg), "target")
	must.ErrorContains(t, ValidatePolicy(policy(map[string]string{"target": "100", "threshold": "1"}), cfg), "threshold")
	must.ErrorContains(t, ValidatePolicy(policy(map[string]string{"target": "100", "max_scale_up": "0"}), cfg), "max_scale_up")
}
