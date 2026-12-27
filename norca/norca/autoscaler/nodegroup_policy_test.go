// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func nodeGroupHarness(t *testing.T, spec map[string]any) (*harness, *fakeObjectScaler) {
	h := newHarness(t, structs.ScalingPolicyEngineExternal, targetValuePolicy(nil), nil)
	objects := &fakeObjectScaler{t: t, store: h.store, clock: h.clock, index: 5000}
	h.deps.ObjectScaler = objects

	must.NoError(t, h.store.UpsertObjectKind(structs.MsgTypeTestSetup, 4000, &structs.ObjectKind{
		Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Schema: `{"type":"object"}`,
		Scale: &structs.ObjectKindScale{SpecPath: "spec.replicas", StatusPath: "status.replicas"},
	}))
	must.NoError(t, h.store.UpsertCustomObject(structs.MsgTypeTestSetup, 4001, &structs.CustomObject{
		ID: "ng-id", Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: "workers-dc-a",
		Generation: 1, Spec: spec,
	}, 0))
	h.newRunner()
	return h, objects
}

func nodeGroupSpec() map[string]any {
	return map[string]any{
		"pool": "workers", "datacenter": "dc-a", "min": float64(1), "max": float64(10),
		"replicas": float64(2), "provider": "lab", "engine": "builtin",
		"policy": map[string]any{
			"evaluation_interval": "30s",
			"cooldown":            "5m",
			"check": map[string]any{"allocated": map[string]any{
				"source": "fake", "query": "cpu", "query_window": "2m", "query_max_age": "10m",
				"strategy": map[string]any{"target-value": map[string]any{"target": float64(50)}},
			}},
		},
	}
}

func evaluateNodeGroup(t *testing.T, h *harness) error {
	handle, ok := h.runner.handles[nodeGroupPolicyPrefix+"workers-dc-a"]
	must.True(t, ok)
	must.NotNil(t, handle.compiled)
	return h.runner.evaluate(context.Background(), handle.compiled)
}

func TestNodeGroupPolicy_Derive(t *testing.T) {
	ci.Parallel(t)

	obj := &structs.CustomObject{Name: "g", Spec: nodeGroupSpec()}
	obj.Spec["node_class"] = "gpu"
	p, err := nodeGroupPolicy(obj)
	must.NoError(t, err)
	must.Eq(t, nodeGroupPolicyPrefix+"g", p.ID)
	must.Eq(t, int64(1), p.Min)
	must.Eq(t, int64(10), p.Max)
	must.True(t, p.Enabled)
	must.Eq(t, "g", p.Target[structs.ScalingTargetNodeGroup])
	must.Eq(t, "workers", p.Target[TargetConfigKeyPool])
	must.Eq(t, "dc-a", p.Target[TargetConfigKeyDatacenter])
	must.Eq(t, "gpu", p.Target[TargetConfigKeyNodeClass])
	must.Eq(t, "true", p.Target["dry-run"]) // enforce is not set

	tp, err := TypedPolicy(p)
	must.NoError(t, err)
	must.Eq(t, 30*time.Second, tp.EvaluationInterval)
	must.Eq(t, 5*time.Minute, tp.Cooldown)
	must.Len(t, 1, tp.Checks)
	must.Eq(t, "allocated", tp.Checks[0].Name)
	must.Eq(t, 2*time.Minute, tp.Checks[0].QueryWindow)
	must.Eq(t, 10*time.Minute, tp.Checks[0].QueryMaxAge)
	must.Eq(t, "target-value", tp.Checks[0].Strategy)

	// enforce, a disabled group and the external engine.
	obj.Spec["enforce"] = true
	p, _ = nodeGroupPolicy(obj)
	_, dry := p.Target["dry-run"]
	must.False(t, dry)
	obj.Spec["enabled"] = false
	p, _ = nodeGroupPolicy(obj)
	must.False(t, p.Enabled)
	obj.Spec["enabled"] = true
	obj.Spec["engine"] = "external"
	p, _ = nodeGroupPolicy(obj)
	must.False(t, p.Enabled)
}

func TestNodeGroupPolicy_Durations(t *testing.T) {
	ci.Parallel(t)
	for in, want := range map[string]time.Duration{
		"45d": 45 * 24 * time.Hour, "15m": 15 * time.Minute, "1h30m": 90 * time.Minute, "": 0,
	} {
		got, err := parseNodeDuration(in)
		must.NoError(t, err)
		must.Eq(t, want, got, must.Sprint(in))
	}
	_, err := parseNodeDuration("soon")
	must.Error(t, err)
}

// TestNodeGroupPolicy_DryRun checks that a group without enforce is
// evaluated and its decision recorded, and spec.replicas stays.
func TestNodeGroupPolicy_DryRun(t *testing.T) {
	ci.Parallel(t)
	h, objects := nodeGroupHarness(t, nodeGroupSpec())

	must.NoError(t, evaluateNodeGroup(t, h))
	must.Len(t, 0, objects.requests())
	obj, err := h.store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-dc-a")
	must.NoError(t, err)
	must.Eq[any](t, float64(2), obj.Spec["replicas"])

	log, err := h.store.ObjectEventLog(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-dc-a")
	must.NoError(t, err)
	must.NotNil(t, log)
	var dry bool
	for _, e := range log.Events {
		if e.Reason == objectReasonDryRun {
			dry = true
		}
	}
	must.True(t, dry)
}

// TestNodeGroupPolicy_Enforce checks that the decision is written to
// spec.replicas, that the cooldown comes from the object's log, and that a
// group that is disabled afterwards is not acted on.
func TestNodeGroupPolicy_Enforce(t *testing.T) {
	ci.Parallel(t)
	spec := nodeGroupSpec()
	spec["enforce"] = true
	h, objects := nodeGroupHarness(t, spec)

	must.NoError(t, evaluateNodeGroup(t, h))
	reqs := objects.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(4), reqs[0].Replicas) // the fake metric is twice the target
	must.Eq(t, "workers-dc-a", reqs[0].Name)
	must.Eq(t, structs.NodeScalingGroup, reqs[0].Group)
	must.Len(t, 0, h.scaler.requests()) // no task group was scaled

	// A new leader respects the cooldown that the object's log records.
	h.newRunner()
	h.clock.Advance(time.Minute)
	must.NoError(t, evaluateNodeGroup(t, h))
	must.Len(t, 1, objects.requests())
}

func TestNodeGroupPolicy_NotPicked(t *testing.T) {
	ci.Parallel(t)
	spec := nodeGroupSpec()
	spec["enabled"] = false
	h, _ := nodeGroupHarness(t, spec)
	_, ok := h.runner.handles[nodeGroupPolicyPrefix+"workers-dc-a"]
	must.False(t, ok)
}

// The checks of a node group never lower it, with or without a missing check:
// the hold names the scale_down block, which does. A check with a value still
// raises the group while another has none.
func TestNodeGroupPolicy_MissingCheck(t *testing.T) {
	ci.Parallel(t)

	for _, tt := range []struct {
		name     string
		value    float64
		expected []int64
		hold     string
	}{
		{name: "low load", value: 10, hold: HoldNodeGroup},
		{name: "high load", value: 100, expected: []int64{4}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := nodeGroupSpec()
			spec["enforce"] = true
			spec["policy"].(map[string]any)["check"].(map[string]any)["sessions"] = map[string]any{
				"source": "lag", "query": "q",
				"strategy": map[string]any{"target-value": map[string]any{"target": float64(5)}},
			}
			h, objects := nodeGroupHarness(t, spec)
			h.apm.value = tt.value
			aliasRunner(h, map[string]*fakeAPM{"lag": {clock: h.clock, err: errNoUsage}})

			must.NoError(t, evaluateNodeGroup(t, h))
			var got []int64
			for _, r := range objects.requests() {
				got = append(got, r.Replicas)
			}
			must.Eq(t, tt.expected, got)
			must.Eq(t, tt.hold, h.runner.status.get(nodeGroupPolicyPrefix+"workers-dc-a").HoldReason)
		})
	}
}

// The policy of a node group is not validated when the group is stored: a
// threshold check on the capacity of the cluster acts on its one data point,
// and a trigger that cannot be met is told as for any stored policy.
func TestNodeGroupPolicy_ThresholdTrigger(t *testing.T) {
	ci.Parallel(t)

	for _, tt := range []struct {
		name     string
		trigger  any
		expected []int64
		message  string
	}{
		{name: "left out", expected: []int64{3}},
		{name: "never met", trigger: float64(5), message: `the source "norca" gives one data point`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := map[string]any{"lower_bound": float64(80), "delta": float64(1)}
			if tt.trigger != nil {
				config["within_bounds_trigger"] = tt.trigger
			}
			spec := nodeGroupSpec()
			spec["enforce"] = true
			spec["policy"].(map[string]any)["check"] = map[string]any{"full": map[string]any{
				"source": "norca", "query": "cluster.cpu_allocated",
				"strategy": map[string]any{"threshold": config},
			}}
			h, objects := nodeGroupHarness(t, spec)
			h.deps.GaugeHistory = func(string, map[string]string, time.Time, time.Time) (float64, float64, int, error) {
				return 90, 90, 4, nil
			}
			h.newRunner()

			must.NoError(t, evaluateNodeGroup(t, h))
			var got []int64
			for _, r := range objects.requests() {
				got = append(got, r.Replicas)
			}
			must.Eq(t, tt.expected, got)
			must.StrContains(t, h.runner.status.get(nodeGroupPolicyPrefix+"workers-dc-a").Message, tt.message)
		})
	}
}

// metric_scope of a node group's check: of a source that cannot know what its
// values are about it is used, and a key on the cluster capacity, which
// nothing refused when the group was stored, is told instead of ignored.
func TestNodeGroupPolicy_MetricScope(t *testing.T) {
	ci.Parallel(t)

	for _, tt := range []struct {
		name          string
		source, query string
		scope         string
		// inStrategy writes the key into the block of the strategy.
		inStrategy bool
		expected   []int64
		message    string
	}{
		// 4 are asked for and 2 run: per instance the wait of 40 is 20.
		{name: "left out", source: "fake", query: "q"},
		{name: "instance", source: "fake", query: "q", scope: "instance"},
		{name: "group", source: "fake", query: "q", scope: "group", expected: []int64{5}},
		{
			name: "cluster capacity", source: "norca", query: "cluster.cpu_allocated", scope: "group",
			message: `"metric_scope" must be left out: the scope of the source "norca" is known`,
		},
		{
			name: "in the strategy", source: "fake", query: "q", scope: "group", inStrategy: true,
			message: `"metric_scope" is a key of the check, not of its strategy "threshold"`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check := map[string]any{
				"source": tt.source, "query": tt.query,
				"strategy": map[string]any{"threshold": map[string]any{
					"lower_bound": float64(30), "delta": float64(1), "within_bounds_trigger": float64(1)}},
			}
			switch {
			case tt.inStrategy:
				check["strategy"].(map[string]any)["threshold"].(map[string]any)["metric_scope"] = tt.scope
			case tt.scope != "":
				check["metric_scope"] = tt.scope
			}
			spec := nodeGroupSpec()
			spec["enforce"] = true
			spec["replicas"] = float64(4)
			spec["policy"].(map[string]any)["check"] = map[string]any{"wait": check}
			h, objects := nodeGroupHarness(t, spec)
			h.apm.value = 40
			h.deps.GaugeHistory = func(string, map[string]string, time.Time, time.Time) (float64, float64, int, error) {
				return 40, 40, 4, nil
			}
			obj, err := h.store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-dc-a")
			must.NoError(t, err)
			obj = obj.Copy()
			obj.Status = map[string]any{"replicas": float64(2)}
			must.NoError(t, h.store.UpsertCustomObject(structs.MsgTypeTestSetup, 4100, obj, obj.ModifyIndex))
			h.newRunner()

			must.NoError(t, evaluateNodeGroup(t, h))
			var got []int64
			for _, r := range objects.requests() {
				got = append(got, r.Replicas)
			}
			must.Eq(t, tt.expected, got)
			must.StrContains(t, h.runner.status.get(nodeGroupPolicyPrefix+"workers-dc-a").Message, tt.message)
		})
	}
}

// A check of a node group that is a dry run writes one event in a cooldown, as
// the one of a task group does.
func TestNodeGroupPolicy_DryRunCooldown(t *testing.T) {
	ci.Parallel(t)
	h, objects := nodeGroupHarness(t, nodeGroupSpec())
	before := objects.index
	for range 10 { // the cooldown is 5 minutes
		must.NoError(t, evaluateNodeGroup(t, h))
		h.clock.Advance(30 * time.Second)
	}
	must.Eq(t, before+1, objects.index)
	must.NoError(t, evaluateNodeGroup(t, h))
	must.Eq(t, before+2, objects.index)
	must.SliceEmpty(t, objects.requests())
}
