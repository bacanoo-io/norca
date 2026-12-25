// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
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
var leaders = map[string]int{"one leader": 0, "a new one each 5 minutes": 10, "a new one each minute": 2}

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
			for i := range 60 {
				c.lookEach(1, each)
				must.True(t, isDegraded(), must.Sprintf("look %d", i))
			}
		})
	}
}

// A node that joined for work and stays without any ends the growth of its group. A wait that
// begins just after the status was written is in it waitsRenewed later.
func TestWaits_EmptyNode(t *testing.T) {
	ci.Parallel(t)
	for name, each := range leaders {
		t.Run(name, func(t *testing.T) {
			c := newRaisedCluster(t)
			must.Eq(t, int64(3), c.looks(1))
			c.joinAll()
			must.LessEq(t, 5*time.Minute+waitsRenewed, c.looksUntil(60, each, c.givenUp))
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
	node := mock.Node()
	node.Datacenter, node.NodePool, node.NodeClass = "dc-a", "workers", ""
	node.Meta = map[string]string{structs.NodeMetaScaleStandby: "workers-a"}
	c.objects.index++
	must.NoError(t, h.store.UpsertNode(structs.MsgTypeTestSetup, c.objects.index, node))
	return c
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

// One check looks at five nodes. The first seven cannot go, so the second check finds one.
func TestWaits_ChecksGoOn(t *testing.T) {
	ci.Parallel(t)
	for name, each := range leaders {
		t.Run(name, func(t *testing.T) {
			m, scaler, _ := heldCluster(t, 7, knowsList)
			c := &raisedCluster{t: t, h: m.h, objects: scaler.fakeObjectScaler}
			took := c.looksUntil(120, each, func() bool { return c.scale("workers-a") == 11 })
			must.LessEq(t, 20*time.Minute, took)
		})
	}
}

// A task group that never runs what was asked for is lowered after settle_timeout.
func TestWaits_Settle(t *testing.T) {
	ci.Parallel(t)
	for name, each := range map[string]int{"one leader": 0, "a new one each 5 minutes": 5, "a new one each minute": 1} {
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
					must.Between(t, 10, minute, 12)
					return
				}
				h.clock.Advance(time.Minute)
			}
			t.Fatal("not lowered in an hour")
		})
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
