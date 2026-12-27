// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// Waits that are longer than the time of a leader. Each test has a case without new leaders,
// and the others must come to the same end in about the same time.

// leaders are the looks after which a new leader begins, 0 for never.
var leaders = map[string]int{"one leader": 0, "a new one each 5 minutes": 10}

// looksUntil looks until done, at most n times, and returns how long that took.
func (c *raisedCluster) looksUntil(n, each int, done func() bool) time.Duration {
	c.t.Helper()
	for i := range n {
		if done() {
			return time.Duration(i) * 30 * time.Second
		}
		c.lookEach(1, each)
	}
	c.t.Fatalf("not in %s", time.Duration(n)*30*time.Second)
	return 0
}

func TestWaits_Unneeded(t *testing.T) {
	ci.Parallel(t)
	for name, each := range leaders {
		t.Run(name, func(t *testing.T) {
			block := map[string]any{"unneeded_for": "10m", "delay_after_add": "0s", "utilization_below": float64(40)}
			h, objects, _ := demandHarness(t, []testGroup{downGroup("workers-a", "dc-a", block)}, nil)
			gauges(h, 3, 20)
			c := &raisedCluster{t: t, h: h, objects: objects}
			took := c.looksUntil(120, each, func() bool { return c.scale("workers-a") == 2 })
			must.Between(t, 10*time.Minute, took, 13*time.Minute)
		})
	}
}

// The group counts as degraded at each look once it was for two minutes, whoever leads.
func TestWaits_Unready(t *testing.T) {
	ci.Parallel(t)
	for name, each := range leaders {
		t.Run(name, func(t *testing.T) {
			h, objects, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a",
				spec: map[string]any{"replicas": float64(5)}, status: map[string]any{"replicas": float64(1)}}}, nil)
			c := &raisedCluster{t: t, h: h, objects: objects}
			isDegraded := func() bool {
				degraded := c.h.runner.degraded.Load()
				return degraded != nil && (*degraded)["workers-a"] != ""
			}
			must.LessEq(t, 3*time.Minute, c.looksUntil(60, each, isDegraded))
			c.lookEach(1, each)
			for i := range 60 {
				c.lookEach(1, each)
				must.True(t, isDegraded(), must.Sprintf("look %d", i))
			}
		})
	}
}

// A node that joined for work and stays without any ends the growth of its group.
func TestWaits_EmptyNode(t *testing.T) {
	ci.Parallel(t)
	for name, each := range leaders {
		t.Run(name, func(t *testing.T) {
			c := newRaisedCluster(t)
			must.Eq(t, int64(3), c.looks(1))
			c.joinAll()
			must.LessEq(t, 8*time.Minute, c.looksUntil(60, each, c.givenUp))
		})
	}
}

// What is known of work is dropped once it is not blocked any more.
func TestWaits_RecordIsDropped(t *testing.T) {
	ci.Parallel(t)
	for name, each := range leaders {
		t.Run(name, func(t *testing.T) {
			c := newRaisedCluster(t)
			c.looks(1)
			c.joinAll()
			c.place("web", 2)
			c.place("web", 3)
			c.setWork(nil)
			took := c.looksUntil(120, each, func() bool { return len(c.status("workers-a", raisedForKey)) == 0 })
			must.Between(t, forgetAfter, took, forgetAfter+4*time.Minute)
		})
	}
}

// status returns a list of the status of the group.
func (c *raisedCluster) status(group, field string) []any {
	_, obj := c.objects.object(structs.NodeScalingGroup, structs.NodeGroupKind, "", group)
	list, _ := obj.Status[field].([]any)
	return list
}

// standbyCluster is a group with one own node that nothing needs, beside a node that stands by.
func standbyCluster(t *testing.T) *raisedCluster {
	g := testGroup{name: "workers-a", dc: "dc-a", spec: map[string]any{"policy": map[string]any{"scale_down": map[string]any{
		"unneeded_for": "5m", "delay_after_add": "0s", "utilization_below": float64(40)}}}}
	h, objects, _ := demandHarness(t, []testGroup{g}, nil)
	gauges(h, 1, 0)
	c := &raisedCluster{t: t, h: h, objects: objects}
	c.join(1)
	c.standBy(1)
	return c
}

// standBy adds n nodes that stand by for the group workers-a from now on.
func (c *raisedCluster) standBy(n int) []*structs.Node {
	c.t.Helper()
	var out []*structs.Node
	for range n {
		node := mock.Node()
		node.Datacenter, node.NodePool, node.NodeClass = "dc-a", "workers", ""
		node.Meta = map[string]string{structs.NodeMetaScaleStandby: "workers-a"}
		node.StatusUpdatedAt = c.h.clock.Now().Unix()
		c.objects.index++
		must.NoError(c.t, c.h.store.UpsertNode(structs.MsgTypeTestSetup, c.objects.index, node))
		out = append(out, node)
	}
	return out
}

// nodeStatus sets the status of the node as its heartbeat, or the lack of it, does.
func (c *raisedCluster) nodeStatus(id, status string) {
	c.t.Helper()
	c.objects.index++
	now := c.h.clock.Now()
	event := structs.NewNodeEvent().SetSubsystem(structs.NodeEventSubsystemCluster).SetMessage(status).SetTimestamp(now)
	must.NoError(c.t, c.h.store.UpdateNodeStatus(structs.MsgTypeTestSetup, c.objects.index, id, status, now.Unix(), event))
}

// The own node goes an hour after the other one is there without a break.
func TestWaits_Standby(t *testing.T) {
	ci.Parallel(t)
	for name, each := range leaders {
		t.Run(name, func(t *testing.T) {
			c := standbyCluster(t)
			took := c.looksUntil(4*120, each, func() bool { return c.scale("workers-a") == 0 })
			must.Between(t, standbySteady, took, standbySteady+30*time.Minute)
		})
	}
}

// However many nodes stand by for a group, it is lowered when it has a node too many.
func TestWaits_ManyStandby(t *testing.T) {
	ci.Parallel(t)
	for _, nodes := range []int{5, 99, 100, 120, 1000} {
		for name, each := range leaders {
			t.Run(fmt.Sprintf("%d stand by, %s", nodes, name), func(t *testing.T) {
				c := unneededCluster(t)
				c.standBy(nodes)
				c.setSpec("workers-a", "policy", map[string]any{}) // it may not be lowered yet
				c.lookEach(130, each)
				must.Eq(t, int64(3), c.scale("workers-a"))
				c.setSpec("workers-a", "policy", map[string]any{"scale_down": map[string]any{
					"unneeded_for": "10m", "delay_after_add": "0s", "utilization_below": float64(40)}})
				took := c.looksUntil(240, each, func() bool { return c.scale("workers-a") < 3 })
				must.Between(t, 10*time.Minute, took, 15*time.Minute)
			})
		}
	}
}

// A node that stands by and is gone for a while must be there for an hour again, whoever leads.
func TestWaits_StandbyComesAndGoes(t *testing.T) {
	ci.Parallel(t)
	for name, each := range leaders {
		t.Run(name, func(t *testing.T) {
			c := standbyCluster(t)
			node := c.standBy(1)[0]
			nodes, err := readStandby(c.h.store)
			must.NoError(t, err)
			for _, other := range nodes["workers-a"] {
				if other.ID != node.ID {
					c.nodeStatus(other.ID, structs.NodeStatusDown) // only one stands by
				}
			}
			for range 6 { // it is down for a minute, and there for 50
				c.nodeStatus(node.ID, structs.NodeStatusDown)
				c.lookEach(2, each)
				c.nodeStatus(node.ID, structs.NodeStatusReady)
				c.lookEach(100, each)
				must.Eq(t, int64(1), c.scale("workers-a"))
			}
			took := c.looksUntil(120, each, func() bool { return c.scale("workers-a") == 0 })
			must.Between(t, 10*time.Minute, took, 20*time.Minute)
		})
	}
}

func TestReadySince(t *testing.T) {
	ci.Parallel(t)
	now := time.Unix(1_700_000_000, 0)
	event := func(subsystem string, minutes int) *structs.NodeEvent {
		return structs.NewNodeEvent().SetSubsystem(subsystem).SetTimestamp(now.Add(-time.Duration(minutes) * time.Minute))
	}
	for name, tc := range map[string]struct {
		events []*structs.NodeEvent
		want   int
	}{
		"no events":               {nil, 0},
		"it joined":               {[]*structs.NodeEvent{event(structs.NodeEventSubsystemCluster, 90)}, 90},
		"it came back":            {[]*structs.NodeEvent{event(structs.NodeEventSubsystemCluster, 90), event(structs.NodeEventSubsystemCluster, 5)}, 5},
		"it was drained":          {[]*structs.NodeEvent{event(structs.NodeEventSubsystemCluster, 90), event(structs.NodeEventSubsystemDrain, 7)}, 7},
		"its driver was broken":   {[]*structs.NodeEvent{event(structs.NodeEventSubsystemCluster, 90), event(structs.NodeEventSubsystemDriver, 5)}, 90},
		"the older ones are gone": {[]*structs.NodeEvent{event(structs.NodeEventSubsystemDriver, 40), event(structs.NodeEventSubsystemDriver, 5)}, 40},
		"its clock differed":      {[]*structs.NodeEvent{event(structs.NodeEventSubsystemClock, 80), event(structs.NodeEventSubsystemDriver, 40)}, 40},
		"only its clock":          {[]*structs.NodeEvent{event(structs.NodeEventSubsystemClock, 80)}, 0},
		"another clock":           {[]*structs.NodeEvent{event(structs.NodeEventSubsystemCluster, -4)}, 0},
	} {
		must.Eq(t, time.Duration(tc.want)*time.Minute, now.Sub(readySince(&structs.Node{Events: tc.events}, now)), must.Sprint(name))
	}
}

// The own node refuses the work, which every node was filtered out for: no other one is added.
func TestWaits_RefusedByOwnNodes(t *testing.T) {
	ci.Parallel(t)
	for name, each := range leaders {
		t.Run(name, func(t *testing.T) {
			c := standbyCluster(t)
			work := bigWork(1, "dc-a")
			work[[2]string{"dc-a", "workers"}][0].Unverifiable = "every node was filtered out"
			c.setWork(work)
			took := c.looksUntil(60, each, func() bool {
				return slices.ContainsFunc(c.status("workers-a", noPlaceForKey), func(raw any) bool { return asMap(raw)["asks"] != any(allWork) })
			})
			must.LessEq(t, 5*time.Minute, took)
		})
	}
}

// One check looks at five nodes, and seven of the twelve cannot go. One leader finds another one
// with its second check. A new leader does not know which nodes were checked and begins with any
// of them, so one check in 38 finds none: there is time for six of these in a row.
func TestWaits_ChecksGoOn(t *testing.T) {
	ci.Parallel(t)
	for name, each := range leaders {
		t.Run(name, func(t *testing.T) {
			m, scaler, _ := heldCluster(t, 7, knowsList)
			c := &raisedCluster{t: t, h: m.h, objects: scaler.fakeObjectScaler}
			took := c.looksUntil(120, each, func() bool { return c.scale("workers-a") == 11 })
			limit := 20 * time.Minute
			if each > 0 {
				limit = 45 * time.Minute
			}
			must.LessEq(t, limit, took)
		})
	}
}

// A task group that never runs what was asked for is lowered after settle_timeout.
func TestWaits_Settle(t *testing.T) {
	ci.Parallel(t)
	for name, each := range map[string]int{"one leader": 0, "a new one each 5 minutes": 5} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
			h.submittedAt(h.clock.Now())
			h.apm.value = 10
			h.setCount(4)
			h.addAlloc(structs.AllocClientStatusPending)
			for minute := range 60 {
				if each > 0 && minute%each == 0 {
					h.newRunner()
				}
				must.NoError(t, h.evaluate())
				if len(h.scaler.requests()) > 0 {
					at := int(DefaultSettleTimeout / time.Minute)
					must.Between(t, at, minute, at+2)
					return
				}
				h.clock.Advance(time.Minute)
			}
			t.Fatal("not lowered in an hour")
		})
	}
}

// Nobody places work while there is no leader. The nodes that joined for it have not
// been tried, so their group is not given up at the first look of the next leader.
func TestWaits_NobodyPlacedTheWork(t *testing.T) {
	ci.Parallel(t)
	for _, gap := range []time.Duration{0, 2 * time.Minute, 4 * time.Minute, time.Hour} {
		t.Run(gap.String(), func(t *testing.T) {
			h, objects, _ := demandHarness(t, []testGroup{
				{name: "workers-a", dc: "dc-a", spec: map[string]any{"max": float64(20)}},
				{name: "workers-b", dc: "dc-a", spec: map[string]any{"max": float64(20), "replicas": float64(2)}, status: map[string]any{"replicas": float64(2)}},
			}, bigWork(1, "dc-a"))
			c := &raisedCluster{t: t, h: h, objects: objects}
			c.join(1)
			c.place("other", 1)
			c.looks(1)
			must.Eq(t, int64(2), c.scale("workers-a"))
			objects.setStatus("workers-a", map[string]any{"joining": float64(1)})
			c.looks(9) // the machine takes 4.5 minutes
			c.join(1)
			c.looks(3) // the node has been there for a minute
			must.Eq(t, int64(2), c.scale("workers-b"))

			h.clock.Advance(gap)
			h.newRunner()
			c.looks(1)
			t.Logf("a %d, b %d, given up %t", c.scale("workers-a"), c.scale("workers-b"), c.givenUp())
			must.Eq(t, int64(2), c.scale("workers-b"))
			must.False(t, c.givenUp())
		})
	}
}

// Nor can an operator write its status then, so that it has not handled the scale is no sign that
// it does not answer.
func TestWaits_OperatorCouldNotAnswer(t *testing.T) {
	ci.Parallel(t)
	for _, gap := range []time.Duration{0, 2 * time.Minute, 4 * time.Minute, time.Hour} {
		t.Run(gap.String(), func(t *testing.T) {
			c := refusedCluster(t, "workers-a", "workers-b")
			c.setSpec("workers-b", "replicas", float64(2))
			c.objects.setStatus("workers-b", map[string]any{"replicas": float64(2)})
			c.setObserved("workers-a")
			c.setObserved("workers-b")
			c.looks(1)
			must.Eq(t, int64(2), c.scale("workers-a"))
			c.looks(1) // the operator has not handled it yet
			c.h.clock.Advance(gap)
			c.h.newRunner()
			c.looks(1)
			t.Logf("a %d, b %d", c.scale("workers-a"), c.scale("workers-b"))
			must.Eq(t, int64(2), c.scale("workers-a"))
			must.Eq(t, int64(2), c.scale("workers-b"))
		})
	}
}

// Nor can a client say that an allocation runs. So the hold of a target that is not settled does
// not end because there was no leader for longer than settle_timeout.
func TestWaits_NobodyCouldReport(t *testing.T) {
	ci.Parallel(t)
	for _, gap := range []time.Duration{0, 5 * time.Minute, 2 * DefaultSettleTimeout} {
		h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
		h.submittedAt(h.clock.Now())
		h.apm.value = 10
		h.setCount(4)
		h.addAlloc(structs.AllocClientStatusPending)
		must.NoError(t, h.evaluate())
		h.clock.Advance(gap)
		h.newRunner()
		for range 4 { // 90 seconds
			must.NoError(t, h.evaluate())
			must.SliceEmpty(t, h.scaler.requests(), must.Sprint(gap))
			h.clock.Advance(30 * time.Second)
		}
		h.clock.Advance(DefaultSettleTimeout)
		must.NoError(t, h.evaluate())
		must.Len(t, 1, h.scaler.requests())
	}
}

// submittedAt sets when the job was submitted, by the clock of the test.
func (h *harness) submittedAt(at time.Time) {
	h.t.Helper()
	job, err := h.store.JobByID(nil, h.job.Namespace, h.job.ID)
	must.NoError(h.t, err)
	job = job.Copy()
	job.SubmitTime = at.UnixNano()
	h.index++
	must.NoError(h.t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, job))
}
