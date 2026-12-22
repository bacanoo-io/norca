// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// TestReconcile_BlockedWorkFitsElsewhere checks that no node is drained for work
// that fits on a node of another unit already: it only waits for its evaluation.
func TestReconcile_BlockedWorkFitsElsewhere(t *testing.T) {
	ci.Parallel(t)

	both := inDatacenters("dc1", "dc2")
	// setup has the unit a in dc1, whose node a-1 can be drained for the work.
	setup := func(t *testing.T, dryRun bool, nodes func(c *ctlHarness)) *ctlHarness {
		c := newCtlHarness(t)
		c.cfg.Trigger, c.cfg.MaxConcurrentDrains, c.cfg.DryRun = TriggerBlocked, 3, dryRun
		c.fragmentedUnit("default", "dc1", "a", 1000)
		nodes(c)
		c.waits("big", 3500, 500, both)
		c.start()
		return c
	}

	for _, tc := range []struct {
		name  string
		nodes func(c *ctlHarness)
		fits  string // the node the work fits on, "" for none
	}{
		{
			name: "in another unit",
			nodes: func(c *ctlHarness) {
				c.fragmentedUnit("default", "dc2", "b", 1000)
				c.addNode("b-9", "default", "dc2")
			},
			fits: "b-9",
		},
		{
			name:  "in a unit that is skipped",
			nodes: func(c *ctlHarness) { c.addNode("b-9", "default", "dc2") },
			fits:  "b-9",
		},
		{
			name:  "in another pool",
			nodes: func(c *ctlHarness) { c.addNode("b-9", "gpu", "dc2") },
		},
		{
			name:  "in another datacenter",
			nodes: func(c *ctlHarness) { c.addNode("b-9", "default", "dc3") },
		},
		{
			name: "on a node that is not eligible",
			nodes: func(c *ctlHarness) {
				c.addNode("b-9", "default", "dc2")
				c.setEligibility("b-9", structs.NodeSchedulingIneligible)
			},
		},
		{
			name: "on a node that drains",
			nodes: func(c *ctlHarness) {
				c.addNode("b-9", "default", "dc2")
				c.operatorDrain("b-9", "ops", nil)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, dryRun := range []bool{false, true} {
				c := setup(t, dryRun, tc.nodes)
				st := c.pass()
				if tc.fits == "" {
					must.Len(t, 1, st.Plans, must.Sprintf("skips: %+v", st.Skips))
					must.Eq(t, "a-1", st.Plans[0].NodeName)
					continue
				}
				must.SliceEmpty(t, st.Plans)
				c.wantStarts()
				must.SliceEmpty(t, c.pub.Of(structs.TypeRebalancePlanned))
				must.Eq(t, "fits_now, "+tc.fits+", it fits on a node without a drain", workStates(st)["big"])
				must.Eq(t, KindNoBlockedWork, skipOfUnit(t, st, "dc1").Kind)
			}
		})
	}
}

// TestReconcile_BlockedWorkFitsRestoredNode checks the pass that makes a node
// eligible again after a manual move. The evaluation of the work is still stored
// as blocked then, and the work fits on that node.
func TestReconcile_BlockedWorkFitsRestoredNode(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) *ctlHarness {
		c := twoWaitingUnits(t)
		c.waits("big", 3500, 500, inDatacenters("dc1", "dc2"))
		c.start()
		c.r.SetLeader(true)
		res := c.move("b-1")
		must.True(t, res.Started, must.Sprintf("%+v", res.Refusal))
		c.r.SetLeader(false)
		c.endAlloc("b-a1")
		c.completeDrain("b-1")
		c.advance(time.Minute)
		return c
	}

	t.Run("restored", func(t *testing.T) {
		c := setup(t)
		st := c.pass()
		must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
		c.wantStarts("b-1")
		must.Eq(t, "fits_now, b-1, it fits on a node without a drain", workStates(st)["big"])
	})

	// The node counts only once it is eligible.
	t.Run("not restored", func(t *testing.T) {
		c := setup(t)
		c.applier.fail = map[string]error{"MarkEligible": errors.New("timeout")}
		snap, err := c.store.Snapshot()
		must.NoError(t, err)
		_, err = c.r.Reconcile(t.Context(), snap)
		must.ErrorContains(t, err, "timeout")
		c.wantStarts("b-1", "a-1")
	})
}

// TestRecheck_BlockedWorkFitsNow checks that a drain does not start when its work
// got room on another node while the pass planned.
func TestRecheck_BlockedWorkFitsNow(t *testing.T) {
	ci.Parallel(t)

	const reason = "not started: default/big group big fits on node %s without a drain"
	for _, tc := range []struct {
		name   string
		before func(c *ctlHarness)
		change func(c *ctlHarness)
		fits   string // "" for none
	}{
		{
			name:   "a node of the unit joined",
			change: func(c *ctlHarness) { c.addNode("a-9", "default", "dc1") },
			fits:   "a-9",
		},
		{
			name:   "a node of a skipped unit joined",
			change: func(c *ctlHarness) { c.addNode("b-9", "default", "dc2") },
			fits:   "b-9",
		},
		{
			name: "a node became eligible",
			before: func(c *ctlHarness) {
				c.addNode("b-9", "default", "dc2")
				c.setEligibility("b-9", structs.NodeSchedulingIneligible)
			},
			change: func(c *ctlHarness) { c.setEligibility("b-9", structs.NodeSchedulingEligible) },
			fits:   "b-9",
		},
		{
			name: "a node lost its allocation",
			before: func(c *ctlHarness) {
				c.addNode("b-9", "default", "dc2")
				c.addAlloc("b-a9", "b-9", c.addJob("other", inDatacenters("dc2")), allocRes(2000, 500))
			},
			change: func(c *ctlHarness) { c.endAlloc("b-a9") },
			fits:   "b-9",
		},
		{
			name:   "a node of another datacenter joined",
			change: func(c *ctlHarness) { c.addNode("c-9", "default", "dc3") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.cfg.Trigger = TriggerBlocked
			c.fragmentedUnit("default", "dc1", "a", 1000)
			if tc.before != nil {
				tc.before(c)
			}
			c.waits("big", 3500, 500, inDatacenters("dc1", "dc2"))
			c.start()
			c.hookSimulation(func(check int32) {
				if check == 1 {
					tc.change(c)
				}
			})

			st := c.pass()

			must.Len(t, 1, st.Plans)
			if tc.fits == "" {
				c.wantStarts("a-1")
				return
			}
			c.wantStarts()
			want := strings.Replace(reason, "%s", tc.fits, 1)
			skip := skipNode(st, "a-1")
			must.Eq(t, KindStartChanged, skip.Kind)
			must.Eq(t, want, skip.Reason)
			must.Eq(t, "planned, a-1, "+want, workStates(st)["big"])
		})
	}
}

// TestFitsNowRefusal_Canceled checks that a canceled pass asks about no further
// node.
func TestFitsNowRefusal_Canceled(t *testing.T) {
	ci.Parallel(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sim := &fakeSimulation{onCheck: cancel, refuse: func(_, _ string) string { return "memory" }}
	nodes := []*structs.Node{{ID: "n1"}, {ID: "n2"}, {ID: "n3"}}

	refusal, err := fitsNowRefusal(ctx, sim, nodes, &BlockedWork{JobID: "big", Group: "big"})

	must.ErrorIs(t, err, context.Canceled)
	must.False(t, refusal.Refused())
	must.Len(t, 1, sim.checks)
}

// TestNodesWithRoom checks which nodes the scheduler is asked about, and that the
// one with the most room comes first.
func TestNodesWithRoom(t *testing.T) {
	ci.Parallel(t)

	in := func(n *Node, pool, dc string) *Node {
		n.Pool, n.Datacenter = pool, dc
		return n
	}
	nodes := []*Node{
		node("exact", "dc1", 1000, 500),
		node("cpu", "dc1", 9000, 499),
		node("memory", "dc1", 999, 9000),
		node("used", "dc1", 2000, 2000, staying("s1", 1001, 0)),
		node("b-double", "dc1", 2000, 1000),
		node("a-double", "dc1", 2000, 5000),
		node("triple", "dc1", 9000, 1500),
		in(node("dc2", "dc2", 9000, 9000), "default", "dc2"),
		in(node("dc3", "dc3", 9000, 9000), "default", "dc3"),
		in(node("gpu", "dc1", 8000, 9000), "gpu", "dc1"),
	}
	names := func(w *BlockedWork) []string {
		var out []string
		for _, n := range nodesWithRoom(nodes, w) {
			out = append(out, n.ID)
		}
		return out
	}

	w := &BlockedWork{NodePool: "default", Datacenters: []string{"dc1", "dc2"}, Ask: Resources{CPU: 1000, MemoryMB: 500}}
	must.Eq(t, []string{"dc2", "triple", "a-double", "b-double", "exact"}, names(w))

	w.NodePool = structs.NodePoolAll
	must.Eq(t, []string{"dc2", "gpu", "triple", "a-double", "b-double", "exact"}, names(w))

	// A group that asks for nothing known here is left to the scheduler.
	w = &BlockedWork{NodePool: "gpu", Datacenters: []string{"*"}}
	must.Eq(t, []string{"gpu"}, names(w))
}

// TestLeastAsk checks that the ask is never more than what the scheduler takes for
// an allocation of the group.
func TestLeastAsk(t *testing.T) {
	ci.Parallel(t)

	task := func(cpu, cores, mem int, lifecycle *structs.TaskLifecycleConfig) *structs.Task {
		return &structs.Task{Lifecycle: lifecycle, Resources: &structs.Resources{
			CPU: cpu, Cores: cores, MemoryMB: mem, MemoryMaxMB: 10 * mem,
		}}
	}
	must.Eq(t, Resources{CPU: 300, MemoryMB: 700}, leastAsk(&structs.TaskGroup{Tasks: []*structs.Task{
		task(100, 0, 100, nil),
		task(200, 0, 200, nil),
		task(900, 2, 400, nil),
		task(5000, 0, 5000, &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart}),
		{},
	}}))
}

// TestFreeRoom checks how often the scheduler is asked about a node.
func TestFreeRoom(t *testing.T) {
	ci.Parallel(t)

	own := dcUnit(node("n1", "dc1", 2000, 2000), node("n2", "dc1", 1000, 1000))
	elsewhere := func(names ...string) []*Node {
		var out []*Node
		for _, name := range names {
			out = append(out, node(name, "dc2", 4000, 4000))
		}
		return out
	}
	work := &BlockedWork{Namespace: "default", JobID: "big", Group: "big", Datacenters: []string{"*"}}
	// refusing is a simulation where the work fits only the nodes named.
	refusing := func(fits ...string) *fakeSimulation {
		return &fakeSimulation{refuse: func(_, nodeID string) string {
			if slices.Contains(fits, nodeID) {
				return ""
			}
			return "memory"
		}}
	}

	t.Run("once in a pass", func(t *testing.T) {
		for _, fits := range [][]string{{"m2"}, nil} {
			f := newFreeRoom(append(elsewhere("m1", "m2"), own.Nodes...))
			sim := refusing(fits...)
			got := f.node(sim, newBudget(0, 0), own, work)
			must.Eq(t, len(fits) > 0, got != nil)
			checks := len(sim.checks)
			must.Positive(t, checks)
			must.True(t, got == f.node(sim, newBudget(0, 0), own, work))
			must.Len(t, checks, sim.checks)
		}
	})

	t.Run("the limit", func(t *testing.T) {
		f := newFreeRoom(append(elsewhere("m1", "m2", "m3"), own.Nodes...))
		f.limit = 2
		sim := refusing("m3")
		must.Nil(t, f.node(sim, newBudget(0, 0), own, work))
		must.Len(t, 4, sim.checks, must.Sprint("two others and the two of the unit"))

		// What was not asked is not known.
		f.limit = 10
		must.NotNil(t, f.node(sim, newBudget(0, 0), own, work))
	})

	t.Run("the budget is used up", func(t *testing.T) {
		f := newFreeRoom(append(elsewhere("m1"), own.Nodes...))
		budget := newBudget(0, 1)
		budget.spend(1)
		sim := refusing("m1", "n2")
		got := f.node(sim, budget, own, work)
		must.NotNil(t, got)
		must.Eq(t, "n2", got.ID)
		must.Len(t, 2, sim.checks)
	})
}

// TestRecheck_BlockedWorkFitsNowBudget checks the start of a drain whose work was
// not checked on the nodes of the other units, for want of budget.
func TestRecheck_BlockedWorkFitsNowBudget(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	c.fragmentedUnit("default", "dc1", "a", 1000)
	c.addNode("b-9", "default", "dc2")
	c.waits("big", 3500, 500, inDatacenters("dc1", "dc2"))
	c.start()
	c.r.unitChecks = 1

	st := c.pass()

	must.Len(t, 1, st.Plans, must.Sprintf("skips: %+v", st.Skips))
	c.wantStarts()
	skip := skipNode(st, "a-1")
	must.Eq(t, KindStartChanged, skip.Kind)
	must.Eq(t, "not started: default/big group big fits on node b-9 without a drain", skip.Reason)
}
