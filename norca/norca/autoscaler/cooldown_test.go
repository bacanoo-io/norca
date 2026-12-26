// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The time of a node on its way is that of node scaling: a target that waits for one is not
// scaled down before the node can be there.
func TestConfig_SettleTimeoutCoversANode(t *testing.T) {
	ci.Parallel(t)
	must.GreaterEq(t, wayTime(nil), DefaultConfig().SettleTimeout)
}

// The cooldown after a scale up is short by default, but never longer than the cooldown,
// nor below what the server allows.
func TestProcessor_CooldownOnScaleUpDefault(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name, cooldown, up string
		least              time.Duration
		expected           time.Duration
	}{
		{name: "nothing is set", expected: 2 * time.Minute},
		{name: "a longer cooldown", cooldown: "20m", expected: 2 * time.Minute},
		{name: "a shorter cooldown", cooldown: "1m", expected: time.Minute},
		{name: "both are set", cooldown: "5m", up: "4m", expected: 4 * time.Minute},
		{name: "the server allows no less than three minutes", least: 3 * time.Minute, expected: 3 * time.Minute},
		{name: "the same with a shorter default cooldown", cooldown: "3m", least: 3 * time.Minute, expected: 3 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := targetValuePolicy(nil)
			delete(doc, "cooldown")
			if tc.cooldown != "" {
				doc["cooldown"] = tc.cooldown
			}
			if tc.up != "" {
				doc["cooldown_on_scale_up"] = tc.up
			}
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, doc, func(c *Config) {
				if tc.least > 0 {
					c.MinCooldown = tc.least
				}
			})
			must.Eq(t, tc.expected, h.runner.handles[h.policyID()].compiled.policy.CooldownOnScaleUp)
		})
	}
}

// A node takes minutes to join, and then until the gauges show it. So a node group waits for its
// whole cooldown after a raise, or its headroom and its reserve are bought twice.
func TestProcessor_CooldownOnScaleUpOfANodeGroup(t *testing.T) {
	ci.Parallel(t)
	c := newRaisedCluster(t)
	policies, err := c.h.runner.readDemandGroups(c.h.clock.Now())
	must.NoError(t, err)
	must.SliceNotEmpty(t, policies)
	for _, g := range policies {
		compiled, _, err := c.h.runner.groupTarget(g)
		must.NoError(t, err)
		must.Eq(t, 5*time.Minute, compiled.policy.Cooldown)
		must.Eq(t, 5*time.Minute, compiled.policy.CooldownOnScaleUp)
	}
}

// After a scale up the next one waits for cooldown_on_scale_up, and a scale down for the whole
// cooldown, also with a new leader.
func TestAutoscaler_ScaleDownAfterAScaleUp(t *testing.T) {
	ci.Parallel(t)
	for _, isNewLeader := range []bool{false, true} {
		for _, tc := range []struct {
			name     string
			value    float64 // the target is 50
			after    time.Duration
			expected int
		}{
			{"more load, in the cooldown of the scale up", 100, 90 * time.Second, 0},
			{"more load, after it", 100, 121 * time.Second, 1},
			{"less load, after it", 10, 121 * time.Second, 0},
			{"less load, just before the end of the cooldown", 10, 299 * time.Second, 0},
			{"less load, after the cooldown", 10, 301 * time.Second, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(map[string]any{"cooldown": "5m"}), nil)
				h.addEvent(h.clock.Now(), 1, pointer.Of(int64(2)), builtinMeta(), false)
				h.apm.value = tc.value
				if !isNewLeader {
					// What this leader remembers holds without the event too, as with a dry run.
					h = newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(map[string]any{"cooldown": "5m"}), nil)
					h.apm.value = tc.value
					h.runner.exec.cooldowns[h.runner.handles[h.policyID()].compiled.key] = cooldownStart{at: h.clock.Now(), up: true}
				}
				h.clock.Advance(tc.after)
				must.NoError(t, h.evaluate())
				must.Len(t, tc.expected, h.scaler.requests())
			})
		}
	}
}

// lowered is a group with a node too many until it has as many as are needed.
type lowered struct {
	*raisedCluster
	ready, needed int64
	share         float64
	at            []time.Duration // when the scale was lowered
	began         time.Time
}

func newLowered(t *testing.T, ready, needed int64) *lowered {
	g := downGroup("workers-a", "dc-a", map[string]any{})
	g.spec["replicas"], g.spec["max"], g.status["replicas"] = float64(ready), float64(20), float64(ready)
	h, objects, _ := demandHarness(t, []testGroup{g}, nil)
	l := &lowered{raisedCluster: &raisedCluster{t: t, h: h, objects: objects}, ready: ready, needed: needed, share: 20, began: h.clock.Now()}
	h.deps.GaugeHistory = func(metric string, _ map[string]string, _, _ time.Time) (float64, float64, int, error) {
		switch metric {
		case metricsstore.MetricClusterNodesReady:
			return float64(l.ready), float64(l.ready), 1, nil
		case metricsstore.MetricClusterCPUAllocated, metricsstore.MetricClusterMemoryAllocated:
			share := l.share
			if l.ready <= l.needed {
				share = 90
			}
			return share, share, 1, nil
		}
		return 0, 0, 0, nil
	}
	h.newRunner()
	return l
}

// looksFor looks each 30 seconds. The operator removes a node a minute after it was asked to.
func (l *lowered) looksFor(d time.Duration) {
	l.t.Helper()
	for end := l.h.clock.Now().Add(d); l.h.clock.Now().Before(end); l.h.clock.Advance(30 * time.Second) {
		n := len(l.objects.requests())
		must.NoError(l.t, l.h.runner.scaleForDemand(context.Background()))
		now := l.h.clock.Now().Sub(l.began)
		if len(l.objects.requests()) > n {
			l.at = append(l.at, now)
		}
		if spec := specReplicas(l.t, l.h, "workers-a"); spec < l.ready && now-l.at[len(l.at)-1] >= time.Minute {
			l.ready = spec
			l.objects.setStatus("workers-a", map[string]any{"replicas": float64(spec)})
		}
	}
}

// The wait of a group with nodes too many does not begin again with each node that goes: the
// next one goes after the cooldown.
func TestScaleDown_GoesOnAfterANode(t *testing.T) {
	ci.Parallel(t)
	l := newLowered(t, 6, 3)
	l.looksFor(time.Hour)
	must.Eq(t, []time.Duration{10 * time.Minute, 15 * time.Minute, 20 * time.Minute}, l.at)

	t.Run("a new leader goes on too", func(t *testing.T) {
		l := newLowered(t, 6, 3)
		l.looksFor(12 * time.Minute)
		l.h.newRunner()
		l.looksFor(time.Hour)
		must.Eq(t, []time.Duration{10 * time.Minute, 15 * time.Minute, 20 * time.Minute}, l.at)
	})
	t.Run("the nodes are used for a moment in the cooldown", func(t *testing.T) {
		l := newLowered(t, 6, 3)
		l.looksFor(12 * time.Minute)
		l.share = 90
		l.looksFor(time.Minute)
		l.share = 20
		l.looksFor(12 * time.Minute) // a wait begins when the cooldown is over
		must.Eq(t, []time.Duration{10 * time.Minute}, l.at)
		l.looksFor(2 * time.Minute)
		must.Eq(t, []time.Duration{10 * time.Minute, 25 * time.Minute}, l.at)
	})
	t.Run("work waits for a moment in the cooldown", func(t *testing.T) {
		l := newLowered(t, 6, 3)
		l.looksFor(12 * time.Minute)
		none := l.h.deps.BlockedDemand
		l.h.deps.BlockedDemand = func() map[[2]string][]Unplaced { return bigWork(1, "dc-a") }
		must.NoError(t, l.h.runner.scaleForDemand(context.Background()))
		l.h.deps.BlockedDemand = none
		must.Nil(t, l.h.runner.waits["workers-a"].byKey[waitUnneeded])
	})
}

// A raise ends the wait, whatever is left of the cooldown of the last node that went.
func TestScaleDown_RaiseEndsTheWait(t *testing.T) {
	ci.Parallel(t)
	l := newLowered(t, 6, 3)
	l.looksFor(12 * time.Minute)
	must.Eq(t, []time.Duration{10 * time.Minute}, l.at)
	_, err := l.objects.ScaleObject(&structs.CustomObjectScaleRequest{
		Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: "workers-a", Replicas: 6,
	})
	must.NoError(t, err)
	l.ready = 6
	l.objects.setStatus("workers-a", map[string]any{"replicas": float64(6)})
	l.looksFor(19 * time.Minute) // delay_after_add and unneeded_for
	must.Len(t, 1, l.at)
	l.looksFor(2 * time.Minute)
	must.Len(t, 2, l.at)
}
