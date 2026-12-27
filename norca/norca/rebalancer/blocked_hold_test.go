// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
)

const bigKey = "default/big/big@0"

// workMeta returns the meta of the blocked work of the job named id, whose group has
// its name.
func (c *ctlHarness) workMeta(id string) string {
	c.t.Helper()
	job := c.storedJob(id)
	return fmt.Sprintf("default/%s/%s@%d.%d", id, id, job.Version, job.CreateIndex)
}

// TestBlockedWork_ID checks that no two works have the same ID, whatever the names
// of their jobs and groups are.
func TestBlockedWork_ID(t *testing.T) {
	ci.Parallel(t)

	works := []*BlockedWork{
		{Namespace: "default", JobID: "etl", Group: "web", JobVersion: 1, JobCreateIndex: 7},
		{Namespace: "default", JobID: "etl", Group: "web", JobVersion: 1, JobCreateIndex: 8},
		{Namespace: "default", JobID: "etl", Group: "web", JobVersion: 2, JobCreateIndex: 7},
		{Namespace: "other", JobID: "etl", Group: "web", JobVersion: 1, JobCreateIndex: 7},
		{Namespace: "default", JobID: "etl", Group: "web@1.7", JobVersion: 1, JobCreateIndex: 7},
		{Namespace: "default", JobID: "etl/daily", Group: "web", JobVersion: 1, JobCreateIndex: 7},
		{Namespace: "default", JobID: "etl", Group: "daily/web", JobVersion: 1, JobCreateIndex: 7},
		{Namespace: "default", JobID: "etl%2Fdaily", Group: "web", JobVersion: 1, JobCreateIndex: 7},
	}
	seen := map[string]*BlockedWork{}
	for _, w := range works {
		must.Nil(t, seen[w.ID()], must.Sprint(w.ID()))
		seen[w.ID()] = w
	}
	must.Eq(t, "default/etl/web@1.7", works[0].ID())
}

// TestReconcile_HoldOfTheSameText checks that the drain for one work holds only that
// work, also when another one has the same text.
func TestReconcile_HoldOfTheSameText(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger, c.cfg.MaxConcurrentDrains = TriggerBlocked, 3
	c.cfg.NodeCooldown = 6 * time.Hour
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.addNode("n-4", "default", "dc1")
	c.addAlloc("n-a4", "n-4", c.addJob("small"), allocRes(1100, 600))
	c.waits("etl/daily", 3500, 500, func(j *structs.Job) { j.TaskGroups[0].Name = "web" })
	c.setEvals("etl/daily", failedGroups("web"))
	// Its turn is later, and it fits on no node.
	c.waits("etl", 100000, 500, priority(1), func(j *structs.Job) { j.TaskGroups[0].Name = "daily/web" })
	c.setEvals("etl", failedGroups("daily/web"))
	c.start()
	c.pass()
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
	first := c.nodeName(c.applier.CallsOf("StartDrain")[0].NodeID)
	c.advance(time.Minute)
	c.completeDrain(first)
	c.addAlloc("taken", first, c.addJob("other"), allocRes(1200, 600))

	c.advance(time.Minute)

	states := workStates(c.pass())

	must.Eq(t, "held, "+first+", the node was drained for it", states["etl/daily"])
	must.StrNotHasPrefix(t, "held", states["etl"])
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
}

// TestReconcile_HoldOfARemovedJob checks that the drain for a job that was removed
// does not hold the work of a job registered later with the same ID.
func TestReconcile_HoldOfARemovedJob(t *testing.T) {
	ci.Parallel(t)

	c := heldHarness(t)
	c.pass()
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
	must.NoError(t, c.store.DeleteJob(c.next(), structs.DefaultNamespace, "big"))
	c.advance(time.Minute)
	c.waits("big", 3400, 500)

	c.pass()

	must.Len(t, 2, c.applier.CallsOf("StartDrain"))
}

// TestReconcile_BlockedWork checks that a drain says what work it is for: in its
// meta, in its reason and in its events.
func TestReconcile_BlockedWork(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.waits("big", 3500, 500)
	c.start()

	st := c.pass()

	starts := c.applier.CallsOf("StartDrain")
	must.Len(t, 1, starts, must.Sprintf("skips: %+v", st.Skips))
	reason := "room for blocked work default/big/big@0, pool default, datacenter dc1, fragmentation 0.603 -> 0.519, " +
		"improvement 0.26, utilization 0.26, 1 allocations, score -0.20"
	must.Eq(t, map[string]string{
		structs.DrainMetaRebalance:              "true",
		structs.DrainMetaRebalanceReason:        reason,
		structs.DrainMetaRebalanceFragmentation: "0.603->0.519",
		structs.DrainMetaRebalanceScope:         "datacenter",
		structs.DrainMetaRebalanceBlockedWork:   c.workMeta("big"),
	}, starts[0].Meta)
	for _, typ := range []string{structs.TypeRebalancePlanned, structs.TypeRebalanceStarted} {
		events := c.pub.Of(typ)
		must.Len(t, 1, events)
		must.Eq(t, bigKey, events[0].BlockedWork)
		must.Eq(t, reason, events[0].Reason)
	}
	must.Eq(t, bigKey, reportPlan(st.Plans[0]).BlockedWork)
}

// heldHarness has the unit n with the candidates n-1 and n-4 and the work "big".
// The node n-1 was drained for it and is eligible again, but other work took its
// room, so the next pass could only drain a node again. The drain started at
// viewNow and the clock is two minutes later; mut changes the harness before the
// first pass.
func heldHarness(t *testing.T, mut ...func(*ctlHarness)) *ctlHarness {
	t.Helper()
	c := newCtlHarness(t)
	c.cfg.Trigger, c.cfg.MaxConcurrentDrains = TriggerBlocked, 3
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.addNode("n-4", "default", "dc1")
	c.addAlloc("n-a4", "n-4", c.addJob("small"), allocRes(1100, 600))
	c.waits("big", 3500, 500, func(j *structs.Job) {
		other := j.TaskGroups[0].Copy()
		other.Name, other.Count = "other", 0
		j.TaskGroups[0].Count = 2
		j.TaskGroups = append(j.TaskGroups, other)
	})
	for _, m := range mut {
		m(c)
	}
	c.start()

	st := c.pass()
	c.wantStarts("n-1")
	must.Eq(t, bigKey, st.Plans[0].Work.Key())
	c.advance(time.Minute)
	c.endAlloc("n-a1")
	c.completeDrain("n-1")
	c.addAlloc("n-t1", "n-1", c.addJob("taker"), allocRes(1000, 500), createdAt(c.clock.Now()))
	c.advance(time.Minute)
	return c
}

// endAlloc stops the allocation named name, and its client reports that it
// ended.
func (c *ctlHarness) endAlloc(name string) {
	c.t.Helper()
	c.stopAlloc(name)
	a, err := c.store.AllocByID(nil, uid(name))
	must.NoError(c.t, err)
	a = a.Copy()
	a.ClientStatus = structs.AllocClientStatusComplete
	must.NoError(c.t, c.store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.next(), []*structs.Allocation{a}))
}

// createdAt sets the time an allocation was created.
func createdAt(at time.Time) func(*structs.Allocation) {
	return func(a *structs.Allocation) { a.CreateTime = at.UnixNano() }
}

// wantStarts checks the names of the nodes whose drain was started so far.
func (c *ctlHarness) wantStarts(names ...string) {
	c.t.Helper()
	var started []string
	for _, call := range c.applier.CallsOf("StartDrain") {
		started = append(started, c.nodeName(call.NodeID))
	}
	must.Eq(c.t, names, started)
}

// heldBy returns the name of the node the only blocked work is held by, "" for
// work that is not held, and until when.
func (c *ctlHarness) heldBy() (string, time.Time) {
	c.t.Helper()
	v, err := BuildView(c.t.Context(), c.store, c.r.cfg, c.clock.Now())
	must.NoError(c.t, err)
	must.Len(c.t, 1, v.Blocked)
	w := v.Blocked[0]
	must.Eq(c.t, w.HeldBy == "", w.HeldUntil.IsZero())
	if w.HeldBy == "" {
		return "", time.Time{}
	}
	for _, n := range v.Nodes {
		if n.ID == w.HeldBy {
			return n.Name, w.HeldUntil
		}
	}
	return w.HeldBy, w.HeldUntil
}

// TestReconcile_BlockedWorkHeld checks that work which is still blocked after its
// drain gets no second one before the hold is over.
func TestReconcile_BlockedWorkHeld(t *testing.T) {
	ci.Parallel(t)

	t.Run("while the drain runs", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.waits("big", 3500, 500, inDatacenters("dc1", "dc2"))
		c.start()
		c.pass()
		c.wantStarts("b-1")
		c.advance(5 * time.Minute)

		st := c.pass()

		c.wantStarts("b-1")
		must.Eq(t, KindNoBlockedWork, st.Skips[len(st.Skips)-1].Kind)
	})

	t.Run("a drain that runs holds beyond the time", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.cfg.NodeCooldown = 0
		c.waits("big", 3500, 500, inDatacenters("dc1", "dc2"))
		c.start()
		c.pass()
		c.advance(c.cfg.DrainTimeout) // not canceled yet

		c.pass()

		c.wantStarts("b-1")
		must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
		c.advance(time.Second)
		st := c.pass()
		must.Len(t, 1, c.applier.CallsOf("CancelDrain"))
		must.Len(t, 1, st.Plans, must.Sprint("the hold ends with the drain"))
	})

	t.Run("within the cooldown", func(t *testing.T) {
		c := heldHarness(t)

		st := c.pass()

		must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
		c.wantStarts("n-1")
		must.SliceEmpty(t, st.Plans)
		c.advance(6*time.Hour - 2*time.Minute - time.Second)
		c.pass()
		c.wantStarts("n-1")
		by, until := c.heldBy()
		must.Eq(t, "n-1", by)
		must.Eq(t, viewNow.Add(6*time.Hour), until)
	})

	t.Run("after the cooldown", func(t *testing.T) {
		c := heldHarness(t)
		c.advance(6*time.Hour - 2*time.Minute)
		c.pass()
		must.Len(t, 2, c.applier.CallsOf("StartDrain"))
	})

	t.Run("by a new leader", func(t *testing.T) {
		c := heldHarness(t)
		c.start()
		c.pass()
		c.wantStarts("n-1")
	})

	t.Run("without a cooldown for drain_timeout", func(t *testing.T) {
		c := heldHarness(t, func(c *ctlHarness) { c.cfg.NodeCooldown = 0 })
		c.pass()
		c.wantStarts("n-1")
		_, until := c.heldBy()
		must.Eq(t, viewNow.Add(time.Hour), until)
		c.advance(58*time.Minute - time.Second)
		c.pass()
		c.wantStarts("n-1")
		c.advance(time.Second)
		c.pass()
		must.Len(t, 2, c.applier.CallsOf("StartDrain"))
	})

	t.Run("not for a new version", func(t *testing.T) {
		c := heldHarness(t)
		job := c.updateJob(c.storedJob("big"), func(j *structs.Job) { j.Priority++ })
		c.blockedEval(job, c.clock.Now(), failedGroups("big"))
		c.pass()
		c.wantStarts("n-1", "n-4")
		must.Eq(t, c.workMeta("big"), c.applier.CallsOf("StartDrain")[1].Meta[structs.DrainMetaRebalanceBlockedWork])
	})

	t.Run("not once the group got an allocation on the node", func(t *testing.T) {
		c := heldHarness(t)
		c.addAlloc("n-b1", "n-1", c.storedJob("big"), allocRes(3500, 500), createdAt(c.clock.Now()))
		c.pass()
		c.wantStarts("n-1", "n-4")
	})
}

// TestBuildView_BlockedWorkHeld checks what lifts the hold of a drain, and what
// does not. The work has two allocations to place.
func TestBuildView_BlockedWorkHeld(t *testing.T) {
	ci.Parallel(t)

	allocOfBig := func(node string, at time.Time, mut ...func(*structs.Allocation)) func(*ctlHarness) {
		return func(c *ctlHarness) {
			c.addAlloc("x-b1", node, c.storedJob("big"), append([]func(*structs.Allocation){createdAt(at)}, mut...)...)
		}
	}
	// After the drain completed.
	for _, tc := range []struct {
		name   string
		change func(*ctlHarness)
		held   bool
	}{
		{name: "nothing changed", change: func(*ctlHarness) {}, held: true},
		{name: "an allocation of the group on the node", change: allocOfBig("n-1", viewNow.Add(time.Minute))},
		{name: "one that ended already", change: func(c *ctlHarness) {
			allocOfBig("n-1", viewNow.Add(time.Minute))(c)
			c.stopAlloc("x-b1")
		}},
		{name: "one from before the drain", change: allocOfBig("n-1", viewNow.Add(-time.Second)), held: true},
		{name: "one on another node", change: allocOfBig("n-2", viewNow.Add(time.Minute)), held: true},
		{name: "one of another group", change: allocOfBig("n-1", viewNow.Add(time.Minute), func(a *structs.Allocation) {
			a.TaskGroup = "other"
		}), held: true},
		{name: "the job has another blocked evaluation", change: func(c *ctlHarness) {
			c.blockedEval(c.storedJob("big"), c.clock.Now(), failedGroups("big"))
		}, held: true},
		{name: "the node is down and registers again", change: func(c *ctlHarness) {
			n := c.node("n-1").Copy()
			n.Status = structs.NodeStatusDown
			must.NoError(c.t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.next(), n))
			n = n.Copy()
			n.Status, n.LastDrain = structs.NodeStatusReady, nil
			must.NoError(c.t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.next(), n))
		}, held: true},
		{name: "the node is down", change: func(c *ctlHarness) { c.setStatus("n-1", structs.NodeStatusDown) }},
		{name: "the node is disconnected", change: func(c *ctlHarness) { c.setStatus("n-1", structs.NodeStatusDisconnected) }},
		{name: "the node is not eligible", change: func(c *ctlHarness) {
			c.setEligibility("n-1", structs.NodeSchedulingIneligible)
		}, held: true},
		{name: "the node is gone", change: func(c *ctlHarness) {
			must.NoError(c.t, c.store.DeleteNode(structs.MsgTypeTestSetup, c.next(), []string{uid("n-1")}))
		}},
		{name: "the node was purged and registered again", change: func(c *ctlHarness) {
			n := c.node("n-1").Copy()
			must.NoError(c.t, c.store.DeleteNode(structs.MsgTypeTestSetup, c.next(), []string{uid("n-1")}))
			must.NoError(c.t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.next(), n, state.NodeUpsertWithNodePool))
		}},
		{name: "an operator drains the node", change: func(c *ctlHarness) { c.operatorDrain("n-1", "ops", nil) }},
		{name: "the node drains itself", change: func(c *ctlHarness) { c.selfDrain("n-1") }, held: true},
		{name: "the node drained itself twice", change: func(c *ctlHarness) {
			c.selfDrain("n-1")
			c.completeDrain("n-1")
			c.advance(time.Minute)
			c.selfDrain("n-1")
			c.completeDrain("n-1")
		}, held: true},
		{name: "an allocation of the group before the node drained itself", change: func(c *ctlHarness) {
			allocOfBig("n-1", viewNow.Add(time.Minute))(c)
			c.selfDrain("n-1")
		}},
		{name: "an operator takes over the drain of the node itself", change: func(c *ctlHarness) {
			c.selfDrain("n-1")
			c.operatorDrain("n-1", "ops", nil)
		}},
		{name: "the node drains itself after the drain of an operator", change: func(c *ctlHarness) {
			c.operatorDrain("n-1", "ops", nil)
			c.completeDrain("n-1")
			c.selfDrain("n-1")
		}},
		{name: "a manual move of the node", change: func(c *ctlHarness) {
			c.setEligibility("n-1", structs.NodeSchedulingEligible)
			c.r.SetLeader(true)
			must.True(c.t, c.move("n-1").Started)
		}},
		{name: "the node is drained for other work", change: func(c *ctlHarness) {
			c.setEligibility("n-1", structs.NodeSchedulingEligible)
			c.operatorDrain("n-1", structs.RebalancerAccessorID, map[string]string{
				structs.DrainMetaRebalance: "true", structs.DrainMetaRebalanceBlockedWork: "default/other/other@0.1",
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := heldHarness(t)
			tc.change(c)

			by, until := c.heldBy()

			if !tc.held {
				must.Eq(t, "", by)
				return
			}
			must.Eq(t, "n-1", by)
			must.Eq(t, viewNow.Add(6*time.Hour), until)
		})
	}

	// While the drain runs.
	for _, tc := range []struct {
		name   string
		change func(*ctlHarness)
		held   bool
	}{
		{name: "nothing changed/running", change: func(*ctlHarness) {}, held: true},
		{name: "the rebalancer cancels the drain", change: func(c *ctlHarness) {
			c.advance(time.Hour + time.Second)
			c.pass()
			must.Len(c.t, 1, c.applier.CallsOf("CancelDrain"))
		}, held: true},
		{name: "an operator cancels the drain", change: func(c *ctlHarness) {
			now := c.clock.Now()
			must.NoError(c.t, c.store.UpdateNodeDrain(structs.MsgTypeTestSetup, c.next(), uid("n-1"), nil, true, now.Unix(),
				nodeEvent(structs.NodeEventSubsystemDrain, "Node drain disabled", now), nil, "ops"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.cfg.Trigger = TriggerBlocked
			c.fragmentedUnit("default", "dc1", "n", 1000)
			c.waits("big", 3500, 500)
			c.start()
			c.pass()
			c.wantStarts("n-1")
			c.advance(time.Minute)
			tc.change(c)

			by, _ := c.heldBy()

			must.Eq(t, tc.held, by == "n-1", must.Sprintf("held by %q", by))
		})
	}
}

// setStatus sets the status of the node named name.
func (c *ctlHarness) setStatus(name, status string) {
	c.t.Helper()
	n := c.node(name).Copy()
	n.Status = status
	must.NoError(c.t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.next(), n))
}

// selfDrain starts the shutdown drain of the node named name.
func (c *ctlHarness) selfDrain(name string) {
	c.t.Helper()
	c.operatorDrain(name, structs.SelfDrainAccessor(uid(name)), map[string]string{"norca_self_drain": "rec"})
}

// TestReconcile_BlockedWorkHeldNode checks that a node which holds a work is not
// drained for another one, which would end the hold, although its cooldown is
// over. An operator may still move it.
func TestReconcile_BlockedWorkHeldNode(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, cooldown time.Duration) *ctlHarness {
		return heldHarness(t, func(c *ctlHarness) {
			c.cfg.NodeCooldown = cooldown
			c.waits("two", 3400, 500)
		})
	}

	t.Run("pass", func(t *testing.T) {
		c := setup(t, 0)

		st := c.pass()

		c.wantStarts("n-1", "n-4")
		must.Eq(t, "default/two/two@0", st.Plans[0].Work.Key())
		skip := skipNode(st, "n-1")
		must.Eq(t, KindCooldown, skip.Kind)
		must.Eq(t, "not a candidate: drained for default/big/big@0, which still waits: not drained again until 2026-12-21T13:00:00Z", skip.Reason)

		// Both nodes hold their work, until the hold is over.
		c.endAlloc("n-a4")
		c.completeDrain("n-4")
		c.addAlloc("n-t4", "n-4", c.storedJob("taker"), allocRes(1000, 500), createdAt(c.clock.Now()))
		for range 5 {
			c.advance(10 * time.Minute)
			c.pass()
		}
		c.wantStarts("n-1", "n-4")
		c.advance(10 * time.Minute)
		c.pass()
		c.wantStarts("n-1", "n-4", "n-1")
	})

	t.Run("the end that comes last is told", func(t *testing.T) {
		for cooldown, want := range map[time.Duration]string{
			5 * time.Minute: "not a candidate: drained for default/big/big@0, which still waits: not drained again until 2026-12-21T13:00:00Z",
			2 * time.Hour:   "not a candidate: in cooldown until 2026-12-21T14:00:00Z",
		} {
			c := setup(t, cooldown)
			must.Eq(t, want, skipNode(c.pass(), "n-1").Reason)
		}
	})

	t.Run("the work does not wait any more", func(t *testing.T) {
		c := setup(t, 0)
		c.setEvals("big", func(e *structs.Evaluation) { e.Status = structs.EvalStatusComplete })
		c.pass()
		c.wantStarts("n-1", "n-1")
	})

	t.Run("manual move", func(t *testing.T) {
		c := setup(t, 0)
		c.pass() // restores n-1, and drains n-4
		c.endAlloc("n-a4")
		c.completeDrain("n-4")
		c.r.SetLeader(true)
		res := c.move("n-1")
		must.True(t, res.Started, must.Sprintf("%+v", res.Refusal))
	})
}

// TestBuildView_BlockedWorkHeldLongest checks that of two drains for one work the
// one that holds longer counts, whatever the order of the nodes.
func TestBuildView_BlockedWorkHeldLongest(t *testing.T) {
	ci.Parallel(t)

	for _, order := range [][]string{{"n-1", "n-2"}, {"n-2", "n-1"}} {
		c := newCtlHarness(t)
		c.cfg.Trigger = TriggerBlocked
		c.addNodes("n", "default", "dc1", 3)
		c.waits("big", 3500, 500)
		for _, n := range order {
			c.operatorDrain(n, structs.RebalancerAccessorID, map[string]string{
				structs.DrainMetaRebalance: "true", structs.DrainMetaRebalanceBlockedWork: c.workMeta("big"),
			})
			c.advance(time.Minute)
		}
		c.start()

		by, until := c.heldBy()

		must.Eq(t, order[1], by)
		must.Eq(t, viewNow.Add(time.Minute+6*time.Hour), until)
	}
}

// setEvals changes the evaluations of the job id.
func (c *ctlHarness) setEvals(id string, mut func(*structs.Evaluation)) {
	c.t.Helper()
	evals, err := c.store.EvalsByJob(nil, structs.DefaultNamespace, id)
	must.NoError(c.t, err)
	must.SliceNotEmpty(c.t, evals)
	changed := make([]*structs.Evaluation, 0, len(evals))
	for _, e := range evals {
		e = e.Copy()
		mut(e)
		changed = append(changed, e)
	}
	must.NoError(c.t, c.store.UpsertEvals(structs.MsgTypeTestSetup, c.next(), changed))
}

// TestRecheck_BlockedWorkGone checks that no drain starts for work that changed
// or got its room while the pass planned.
func TestRecheck_BlockedWorkGone(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name   string
		change func(c *ctlHarness)
		kind   SkipKind // "" when the drain starts
		reason string
	}{
		{
			name: "the evaluation was unblocked",
			change: func(c *ctlHarness) {
				c.setEvals("big", func(e *structs.Evaluation) { e.Status = structs.EvalStatusPending })
			},
			kind: KindStartChanged, reason: reasonWorkChanged,
		},
		{
			name:   "the evaluation waits for another group",
			change: func(c *ctlHarness) { c.setEvals("big", failedGroups("other")) },
			kind:   KindStartChanged, reason: reasonWorkChanged,
		},
		{
			name: "a new version of the job is blocked",
			change: func(c *ctlHarness) {
				job := c.updateJob(c.storedJob("big"), func(j *structs.Job) { j.Priority++ })
				c.blockedEval(job, c.clock.Now(), failedGroups("big"))
			},
			kind: KindStartChanged, reason: reasonWorkChanged,
		},
		{
			name: "the job is gone",
			change: func(c *ctlHarness) {
				must.NoError(c.t, c.store.DeleteJob(c.next(), structs.DefaultNamespace, "big"))
			},
			kind: KindStartChanged, reason: reasonWorkChanged,
		},
		{
			// The version number starts over.
			name: "the job was purged and registered again, larger",
			change: func(c *ctlHarness) {
				must.NoError(c.t, c.store.DeleteJob(c.next(), structs.DefaultNamespace, "big"))
				c.waits("big", 100, 9000)
			},
			kind: KindStartChanged, reason: reasonWorkChanged,
		},
		{
			// Its drain would move work of a higher priority now.
			name: "the job was purged and registered again, with a lower priority",
			change: func(c *ctlHarness) {
				must.NoError(c.t, c.store.DeleteJob(c.next(), structs.DefaultNamespace, "big"))
				c.waits("big", 3500, 500, priority(10))
			},
			kind: KindStartChanged, reason: reasonWorkChanged,
		},
		{
			name: "the group got its allocation, but the evaluation is still there",
			change: func(c *ctlHarness) {
				c.addAlloc("o-b1", "o-1", c.storedJob("big"))
			},
			kind: KindStartChanged, reason: reasonWorkChanged,
		},
		{
			// A start of an earlier pass whose outcome was unknown.
			name: "another drain for it runs",
			change: func(c *ctlHarness) {
				c.operatorDrain("o-1", structs.RebalancerAccessorID, map[string]string{
					structs.DrainMetaRebalance: "true", structs.DrainMetaRebalanceBlockedWork: c.workMeta("big"),
				})
			},
			kind: KindStartChanged, reason: reasonWorkChanged,
		},
		{
			name: "it is blocked anew",
			change: func(c *ctlHarness) {
				c.setEvals("big", func(e *structs.Evaluation) { e.Status = structs.EvalStatusCancelled })
				c.blockedEval(c.storedJob("big"), c.clock.Now(), failedGroups("big"))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.cfg.Trigger, c.cfg.MaxConcurrentDrains = TriggerBlocked, 3
			c.fragmentedUnit("default", "dc1", "n", 1000)
			c.addNode("o-1", "other", "dc1")
			c.waits("big", 3500, 500)
			c.start()
			c.hookSimulation(func(check int32) {
				if check == 1 {
					tc.change(c)
				}
			})

			st := c.pass()

			must.Len(t, 1, st.Plans)
			must.Len(t, 1, c.pub.Of(structs.TypeRebalancePlanned))
			if tc.kind == "" {
				c.wantStarts("n-1")
				return
			}
			must.SliceEmpty(t, c.applier.Calls())
			must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceStarted))
			skip := skipNode(st, "n-1")
			must.Eq(t, tc.kind, skip.Kind)
			must.Eq(t, tc.reason, skip.Reason)
			must.Eq(t, []BlockedWorkStatus{{
				Namespace: "default", JobID: "big", Group: "big", Priority: 50, Since: viewNow,
				State: structs.RebalancerWorkPlanned, NodeID: uid("n-1"), NodeName: "n-1", Reason: tc.reason,
			}}, st.BlockedWork)
		})
	}
}

// TestRecheck_BlockedWorkNodeHeldAnew checks that a node is not drained for one
// work when another one, that it was drained for before, waits again since the pass
// read the state: the drain would end the hold.
func TestRecheck_BlockedWorkNodeHeldAnew(t *testing.T) {
	ci.Parallel(t)

	status := func(c *ctlHarness, status string) {
		c.setEvals("big", func(e *structs.Evaluation) { e.Status = status })
	}
	setup := func(t *testing.T) *ctlHarness {
		c := heldHarness(t, func(c *ctlHarness) {
			c.cfg.NodeCooldown = 0
			c.waits("two", 3400, 500, onNode("n-1"))
		})
		status(c, structs.EvalStatusComplete)
		return c
	}

	t.Run("it waits again", func(t *testing.T) {
		c := setup(t)
		c.hookSimulation(func(check int32) {
			if check == 1 {
				status(c, structs.EvalStatusBlocked)
			}
		})
		st := c.pass()
		must.Len(t, 1, st.Plans)
		must.Eq(t, "default/two/two@0", st.Plans[0].Work.Key())
		c.wantStarts("n-1")
		skip := skipNode(st, "n-1")
		must.Eq(t, KindStartChanged, skip.Kind)
		must.Eq(t, reasonStartChanged, skip.Reason)
	})

	t.Run("it does not wait", func(t *testing.T) {
		c := setup(t)
		c.pass()
		c.wantStarts("n-1", "n-1")
	})
}

// TestRecheck_BlockedWorkFailedRead checks that a pass starts nothing when it
// cannot read the evaluations of the work.
func TestRecheck_BlockedWorkFailedRead(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.waits("big", 3500, 500)
	c.start()
	broken := errors.New("broken")
	snapshot := c.r.deps.Snapshot
	c.r.deps.Snapshot = func() (StateReader, error) {
		s, err := snapshot()
		return &brokenEvals{StateReader: s, job: "big", err: broken}, err
	}
	snap, err := c.store.Snapshot()
	must.NoError(t, err)

	st, err := c.r.Reconcile(t.Context(), snap)

	must.ErrorIs(t, err, broken)
	must.SliceEmpty(t, c.applier.Calls())
	must.Eq(t, "not started: the pass ended before its start", st.BlockedWork[0].Reason)
}

// brokenEvals fails to read the evaluations of one job.
type brokenEvals struct {
	StateReader
	job string
	err error
}

func (s *brokenEvals) EvalsByJob(ws memdb.WatchSet, namespace, jobID string) ([]*structs.Evaluation, error) {
	if jobID == s.job {
		return nil, s.err
	}
	return s.StateReader.EvalsByJob(ws, namespace, jobID)
}

// TestRecheck_BlockedWorkQuota checks that two works of one quota, which has
// room for one of them, do not get a drain each: neither in one pass nor in the
// next one, while the first drain runs or its work is not placed yet.
func TestRecheck_BlockedWorkQuota(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, quota int) *ctlHarness {
		c := twoWaitingUnits(t)
		c.cfg.MaxConcurrentDrains = 3
		team := c.quotaOf(quota)
		c.waits("first", 3500, 500, team, priority(90), inDatacenters("dc1"))
		c.waits("second", 3500, 500, team, inDatacenters("dc2"))
		c.start()
		return c
	}
	refused := func(t *testing.T, st *Status) {
		t.Helper()
		skip := skipNode(st, "b-1")
		must.Eq(t, KindBlockedWorkNoFit, skip.Kind)
		must.Eq(t, "team/second group second: quota: cpu exhausted (7000 > 4000)", skip.Reason)
	}

	t.Run("room for one", func(t *testing.T) {
		c := setup(t, 4000)
		st := c.pass()
		must.Len(t, 1, st.Plans)
		c.wantStarts("a-1")
		refused(t, st)

		c.advance(time.Minute)
		refused(t, c.pass())
		c.wantStarts("a-1")

		// The allocation is stopped, and its client did not end it yet.
		c.stopAlloc("a-a1")
		c.advance(time.Minute)
		refused(t, c.pass())
		c.wantStarts("a-1")

		// The drain is complete, and the client did not end the allocation yet.
		c.completeDrain("a-1")
		c.advance(time.Minute)
		refused(t, c.pass())
		c.wantStarts("a-1")

		// The evaluation did not run yet.
		c.endAlloc("a-a1")
		c.advance(time.Minute)
		refused(t, c.pass())
		must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
		c.wantStarts("a-1")

		// The room is taken by other work, which has no quota: the first work
		// does not get it, and the second one may have the quota.
		c.addAlloc("a-t1", "a-1", c.addJob("taker"), allocRes(1000, 500))
		c.advance(time.Minute)
		c.pass()
		c.wantStarts("a-1", "b-1")
	})

	t.Run("room for both", func(t *testing.T) {
		c := setup(t, 8000)
		c.pass()
		c.wantStarts("a-1", "b-1")
	})
}

// TestMove_NoBlockedWorkInTheMeta checks that a manual move holds no work, with
// the trigger "blocked" too.
func TestMove_NoBlockedWorkInTheMeta(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.waits("big", 3500, 500)
	c.leader()

	res := c.move("n-1")

	must.True(t, res.Started, must.Sprint(res.Refusal))
	must.Eq(t, "", res.Plan.BlockedWork)
	meta := c.applier.CallsOf("StartDrain")[0].Meta
	must.MapNotContainsKey(t, meta, structs.DrainMetaRebalanceBlockedWork)
	must.True(t, strings.HasPrefix(meta[structs.DrainMetaRebalanceReason], "pool default, "))
	by, _ := c.heldBy()
	must.Eq(t, "", by)
}
