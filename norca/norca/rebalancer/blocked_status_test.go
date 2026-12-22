// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// workStates returns "<state>, <node>, <reason>" of the works of st by job.
func workStates(st *Status) map[string]string {
	out := map[string]string{}
	for _, w := range st.BlockedWork {
		out[w.JobID] = fmt.Sprintf("%s, %s, %s", w.State, w.NodeName, w.Reason)
	}
	return out
}

// TestReconcile_BlockedWorkStatus checks the state of works in one unit and
// outside of it.
func TestReconcile_BlockedWorkStatus(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) *ctlHarness {
		c := newCtlHarness(t)
		c.cfg.Trigger, c.cfg.MinPoolNodes = TriggerBlocked, 2
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.addNode("e-1", "default", "dc2")
		c.addNode("d-1", "default", "dc3", func(n *structs.Node) { n.Status = structs.NodeStatusDown })
		c.waits("fits", 2800, 500, priority(95))
		c.waits("no-fit", 3500, 500, priority(90), nowhere)
		c.waits("big", 3500, 500, priority(80))
		c.waits("later", 3400, 500, priority(70))
		c.waits("skipped", 3500, 500, priority(60), inDatacenters("dc2"))
		c.waits("outside", 3500, 500, priority(55), inDatacenters("dc9"))
		return c
	}
	others := map[string]string{
		"fits":    "fits_now, n-1, it fits on a node without a drain",
		"no-fit":  "no_fit, , 1 nodes checked, ${meta.rack} = none (1)",
		"later":   "not_checked, , default/big/big@0 comes first in its unit",
		"skipped": "not_checked, , unit default/dc2 is skipped: 1 schedulable nodes, fewer than min_pool_nodes 2",
		"outside": "not_checked, , no ready node is in its node pool and datacenters",
	}
	with := func(big string) map[string]string {
		out := map[string]string{"big": big}
		for k, v := range others {
			out[k] = v
		}
		return out
	}

	t.Run("started", func(t *testing.T) {
		c := setup(t)
		c.start()

		st := c.pass()

		must.Eq(t, with("planned, n-1, the drain was started"), workStates(st))
		must.Eq(t, BlockedWorkStatus{
			Namespace: "default", JobID: "fits", Group: "fits", Priority: 95, Since: viewNow,
			State: structs.RebalancerWorkFitsNow, NodeID: uid("n-1"), NodeName: "n-1",
			Reason: "it fits on a node without a drain",
		}, st.BlockedWork[0])
		var order []string
		for _, w := range st.BlockedWork {
			order = append(order, w.JobID)
		}
		must.Eq(t, []string{"fits", "no-fit", "big", "later", "skipped", "outside"}, order)
		must.Eq(t, st.BlockedWork, c.r.Status().BlockedWork)
	})

	t.Run("dry_run", func(t *testing.T) {
		c := setup(t)
		c.cfg.DryRun = true
		c.start()
		must.Eq(t, with("planned, n-1, dry_run: the drain would start"), workStates(c.pass()))
	})

	t.Run("no slot", func(t *testing.T) {
		c := setup(t)
		c.addNode("o-1", "other", "dc1")
		c.operatorDrain("o-1", "ops", nil)
		c.start()
		must.Eq(t, with("planned, n-1, max_concurrent_drains reached"), workStates(c.pass()))
	})

	t.Run("held", func(t *testing.T) {
		c := setup(t)
		c.start()
		c.pass()
		c.advance(time.Minute)

		st := c.pass()

		must.Eq(t, "held, n-1, the drain for it runs", workStates(st)["big"])
		must.Eq(t, viewNow.Add(6*time.Hour), st.BlockedWork[2].HeldUntil)
		must.Eq(t, uid("n-1"), st.BlockedWork[2].NodeID)
		must.Eq(t, "not_checked, , unit default/dc1 is skipped: node "+uid("n-1")+" of the unit is draining", workStates(st)["no-fit"])

		c.endAlloc("n-a1")
		c.completeDrain("n-1")
		c.advance(time.Minute)
		must.Eq(t, "held, n-1, the node was drained for it", workStates(c.pass())["big"])
	})

	t.Run("held by a canceled drain", func(t *testing.T) {
		c := setup(t)
		c.start()
		c.pass()
		c.advance(time.Hour + time.Second)
		must.Eq(t, "held, n-1, the drain for it was canceled: drain_timeout 1h0m0s exceeded", workStates(c.pass())["big"])
	})

	t.Run("another trigger", func(t *testing.T) {
		c := setup(t)
		c.cfg.Trigger = TriggerFragmentation
		c.start()
		must.SliceEmpty(t, c.pass().BlockedWork)
	})
}

// TestReconcile_BlockedWorkNoFit checks what is told about work without a plan:
// the reasons of all candidates, by how many of them have it.
func TestReconcile_BlockedWorkNoFit(t *testing.T) {
	ci.Parallel(t)

	more := func(c *ctlHarness) {
		for i := 4; i <= 6; i++ {
			name := fmt.Sprintf("n-%d", i)
			c.addNode(name, "default", "dc1")
			c.addAlloc("a-"+name, name, c.addJob("small-"+name), allocRes(int64(1000+10*i), 500))
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(c *ctlHarness)
		want  string
	}{
		{
			name:  "one reason for every candidate",
			setup: func(c *ctlHarness) { more(c); c.waits("big", 100, 9000) },
			want:  "no_fit, , 4 nodes checked, memory (4)",
		},
		{
			name: "the drain of the only node with room is refused",
			setup: func(c *ctlHarness) {
				more(c)
				c.updateJob(c.storedJob("small-n-5"), prefersNode("n-5"))
				c.waits("big", 3500, 500, onNode("n-5"))
			},
			want: "no_fit, , 4 nodes checked, ${node.unique.name} = n-5 (3), its drain is refused: score_loss (1)",
		},
		{
			name: "no node may be drained",
			setup: func(c *ctlHarness) {
				c.cfg.MaxCandidateUtilization = 0.1
				c.waits("big", 3500, 500)
			},
			want: "no_fit, , no node of its units may be drained: see the skips",
		},
		{
			name: "candidates are left for later",
			setup: func(c *ctlHarness) {
				more(c)
				c.waits("big", 100, 9000)
			},
			want: "no_fit, , 2 nodes checked, memory (2); 2 nodes wait for a later pass",
		},
		{
			name:  "nothing to place",
			setup: func(c *ctlHarness) { c.addAlloc("x-b1", "n-2", c.waits("big", 3500, 500), allocRes(1, 1)) },
			want:  "not_checked, , the scheduler has nothing to place",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.cfg.Trigger = TriggerBlocked
			c.fragmentedUnit("default", "dc1", "n", 1000)
			tc.setup(c)
			c.start()
			if tc.name == "candidates are left for later" {
				// The check of the work on six nodes, and two candidates.
				c.r.unitChecks = beginChecks + 6 + beginChecks + 2
			}

			must.Eq(t, map[string]string{"big": tc.want}, workStates(c.pass()))
		})
	}
}

// TestReconcile_BlockedWorkUnits checks the one state of a work that differs from
// unit to unit.
func TestReconcile_BlockedWorkUnits(t *testing.T) {
	ci.Parallel(t)

	both := inDatacenters("dc1", "dc2")
	t.Run("planned before no_fit", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.waits("big", 3500, 500, both, onNode("b-1"))
		c.start()
		must.Eq(t, "planned, b-1, the drain was started", workStates(c.pass())["big"])
	})

	t.Run("held before fits_now", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.waits("big", 3500, 500, both)
		c.start()
		c.pass()
		c.addNode("a-9", "default", "dc1")
		c.advance(time.Minute)
		must.Eq(t, "held, b-1, the drain for it runs", workStates(c.pass())["big"])
	})

	t.Run("fits_now before no_fit", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.addNode("b-9", "default", "dc2")
		c.waits("big", 3500, 500, both, onNode("b-9"))
		c.start()
		must.Eq(t, "fits_now, b-9, it fits on a node without a drain", workStates(c.pass())["big"])
	})

	t.Run("no_fit counts the nodes of all units", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.waits("big", 3500, 500, both, nowhere)
		c.start()
		must.Eq(t, "no_fit, , 2 nodes checked, ${meta.rack} = none (2)", workStates(c.pass())["big"])
	})

	t.Run("no_fit before not_checked", func(t *testing.T) {
		c := twoWaitingUnits(t)
		for i := range maxUnitWork {
			c.waits(fmt.Sprintf("high-%d", i), 3500, 500, priority(90), nowhere, inDatacenters("dc1"))
		}
		c.waits("both", 3500, 500, both, nowhere)
		c.waits("eleventh", 3500, 500, priority(40), nowhere, inDatacenters("dc1"))
		c.start()
		states := workStates(c.pass())
		must.Eq(t, "no_fit, , 1 nodes checked, ${meta.rack} = none (1); not checked in 1 unit: "+reasonWorkLimit, states["both"])
		must.Eq(t, "not_checked, , a pass checks only 10 works of a unit, this one in another pass", states["eleventh"])
	})

	t.Run("no_fit and a skipped unit", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.addNode("e-1", "default", "dc3")
		c.addNode("f-1", "default", "dc4")
		c.addNode("g-1", "other", "dc3")
		c.waits("one", 3500, 500, nowhere, inDatacenters("dc1", "dc3"))
		c.waits("two", 3500, 500, nowhere, inDatacenters("*"))
		c.start()
		states := workStates(c.pass())
		const skipped = "unit default/dc3 is skipped: 1 schedulable nodes, fewer than min_pool_nodes 3"
		must.Eq(t, "no_fit, , 1 nodes checked, ${meta.rack} = none (1); not checked in 1 unit: "+skipped, states["one"])
		must.Eq(t, "no_fit, , 2 nodes checked, ${meta.rack} = none (2); not checked in 2 units: "+skipped, states["two"])
	})

	// The better drain of b-1 for "big" makes that of a-1 needless.
	t.Run("the plan of the unit is dropped", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.waits("big", 3500, 500, both, priority(90))
		c.waits("in-a", 3500, 500, inDatacenters("dc1"))
		c.waits("in-b", 3500, 500, inDatacenters("dc2"))
		c.start()
		st := c.pass()
		c.wantStarts("b-1")
		states := workStates(st)
		must.Eq(t, "not_checked, , the search of its unit ended with default/big/big@0, which gets no drain there: this one in another pass", states["in-a"])
		must.Eq(t, "not_checked, , default/big/big@0 comes first in its unit", states["in-b"])
	})

	t.Run("the budget of the pass", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.waits("one", 3500, 500, nowhere, inDatacenters("dc1"))
		c.waits("two", 3500, 500, nowhere, inDatacenters("dc2"))
		c.start()
		c.r.passChecks = 1
		states := workStates(c.pass())
		must.Eq(t, "no_fit, , 1 nodes checked, ${meta.rack} = none (1)", states["one"])
		must.Eq(t, "not_checked, , "+reasonPassLimit, states["two"])
	})

	t.Run("the region scope", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.cfg.Scope, c.cfg.NodePools = ScopeRegion, []string{"other"}
		c.waits("two", 3500, 500, inDatacenters("dc2"))
		c.waits("none", 3500, 500, inDatacenters("dc9"))
		c.start()
		states := workStates(c.pass())
		must.Eq(t, "not_checked, , unit default/* is skipped: node pool not in node_pools", states["two"])
		must.Eq(t, "not_checked, , no ready node is in its node pool and datacenters", states["none"])
	})

	t.Run("the region scope, no ready node in the datacenter", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.cfg.Scope = ScopeRegion
		c.addNode("d-1", "default", "dc3", func(n *structs.Node) { n.Status = structs.NodeStatusDown })
		c.waits("three", 3500, 500, inDatacenters("dc3"))
		c.start()
		must.Eq(t, "not_checked, , no ready node is in its node pool and datacenters", workStates(c.pass())["three"])
	})
}

// TestReconcile_BlockedWorkHeldReason checks what the status tells about the node
// that holds a work.
func TestReconcile_BlockedWorkHeldReason(t *testing.T) {
	ci.Parallel(t)

	canceled := func(c *ctlHarness) {
		c.advance(time.Hour)
		c.pass()
		must.Len(c.t, 1, c.applier.CallsOf("CancelDrain"))
	}
	for _, tc := range []struct {
		name   string
		change func(c *ctlHarness)
		want   string
	}{
		{name: "running", change: func(*ctlHarness) {}, want: "the drain for it runs"},
		{name: "complete", change: func(c *ctlHarness) { c.completeDrain("n-1") }, want: "the node was drained for it"},
		{name: "canceled", change: canceled, want: "the drain for it was canceled: drain_timeout 1h0m0s exceeded"},
		{
			name: "canceled, not eligible",
			change: func(c *ctlHarness) {
				canceled(c)
				c.setEligibility("n-1", structs.NodeSchedulingIneligible)
			},
			want: "the drain for it was canceled: drain_timeout 1h0m0s exceeded; the node is not eligible",
		},
		{
			name: "the node shuts down",
			change: func(c *ctlHarness) {
				c.completeDrain("n-1")
				c.selfDrain("n-1")
			},
			want: "the node was drained for it, but is not eligible",
		},
		{
			name: "the node is back after a shutdown",
			change: func(c *ctlHarness) {
				c.completeDrain("n-1")
				c.selfDrain("n-1")
				c.completeDrain("n-1")
				c.setEligibility("n-1", structs.NodeSchedulingEligible)
			},
			want: "the node was drained for it",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.cfg.Trigger = TriggerBlocked
			c.fragmentedUnit("default", "dc1", "n", 1000)
			c.waits("big", 3500, 500)
			c.start()
			c.pass()
			c.advance(time.Minute)
			tc.change(c)
			c.advance(time.Minute)

			must.Eq(t, "held, n-1, "+tc.want, workStates(c.pass())["big"])
		})
	}
}

// TestReconcile_BlockedWorkChecked checks the mark that tells an empty list from
// one of a pass that did not look.
func TestReconcile_BlockedWorkChecked(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	must.True(t, c.pass().BlockedWorkChecked, must.Sprint("no work waits"))
	must.True(t, c.r.Report("s").LastPass.BlockedWorkChecked)

	c = newCtlHarness(t)
	c.cfg.Trigger = TriggerFragmentation
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	must.False(t, c.pass().BlockedWorkChecked, must.Sprint("another trigger"))

	c = newCtlHarness(t)
	c.cfg.Trigger, c.cfg.Enabled = TriggerBlocked, false
	c.waits("big", 3500, 500)
	c.start()
	st := c.pass()
	must.True(t, st.Supervising)
	must.False(t, st.BlockedWorkChecked, must.Sprint("disabled"))

	c = newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.waits("big", 3500, 500)
	c.start()
	snap, err := c.store.Snapshot()
	must.NoError(t, err)
	st, err = c.r.Reconcile(t.Context(), &brokenEvals{StateReader: snap, job: "job-n", err: errors.New("broken")})
	must.ErrorContains(t, err, "broken")
	must.False(t, st.BlockedWorkChecked, must.Sprint("a failed pass"))
}

// orderBreaks is a simulation that fails once the pass orders its plans, the first
// thing that clones one.
type orderBreaks struct {
	Simulation
	broken *atomic.Bool
}

func (s *orderBreaks) Clone() Simulation {
	s.broken.Store(true)
	return &orderBreaks{Simulation: s.Simulation.Clone(), broken: s.broken}
}

func (s *orderBreaks) BeginGroup(w *BlockedWork) error {
	if s.broken.Load() {
		return errors.New("broken")
	}
	return s.Simulation.BeginGroup(w)
}

// TestReconcile_BlockedWorkCheckedOrder checks that a pass which fails while it
// orders its plans tells nothing about the works: the plans it has are not those
// it would have started.
func TestReconcile_BlockedWorkCheckedOrder(t *testing.T) {
	ci.Parallel(t)

	c := twoWaitingUnits(t)
	c.waits("first", 3500, 500, inDatacenters("dc1"))
	c.waits("second", 3500, 500, inDatacenters("dc2"))
	c.start()
	newSimulation, broken := c.r.newSimulation, &atomic.Bool{}
	c.r.newSimulation = func(s StateReader) Simulation {
		return &orderBreaks{Simulation: newSimulation(s), broken: broken}
	}
	snap, err := c.store.Snapshot()
	must.NoError(t, err)

	st, err := c.r.Reconcile(t.Context(), snap)

	must.ErrorContains(t, err, "broken")
	must.True(t, broken.Load())
	must.False(t, st.BlockedWorkChecked)
	must.SliceEmpty(t, st.BlockedWork)
	c.wantStarts()
}

// TestReconcile_BlockedWorkRows checks the bound of the list.
func TestReconcile_BlockedWorkRows(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	for i := range maxStatusWork + 5 {
		c.waits(fmt.Sprintf("job-%03d", i), 3500, 500)
	}
	c.start()

	st := c.pass()

	must.Len(t, maxStatusWork, st.BlockedWork)
	must.Eq(t, 5, st.BlockedWorkDropped)
	must.Eq(t, "job-000", st.BlockedWork[0].JobID)
	must.Eq(t, "job-199", st.BlockedWork[maxStatusWork-1].JobID)
	must.Eq(t, 5, c.r.Report("s").LastPass.BlockedWorkDropped)
}

// TestReport_BlockedWork checks the wire form of the works and of the trigger.
func TestReport_BlockedWork(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	r := c.start()
	must.Eq(t, "blocked", r.Report("s").Config.Trigger)
	r.status = &Status{BlockedWork: []BlockedWorkStatus{{
		Namespace: "ns", JobID: "j", Group: "g", JobVersion: 3, Priority: 70, Since: viewNow,
		State: "held", NodeID: "n1", NodeName: "node-1", HeldUntil: viewNow.Add(time.Hour), Reason: "why",
	}}, BlockedWorkDropped: 2, BlockedWorkChecked: true}

	p := r.Report("s").LastPass

	must.Eq(t, []*structs.RebalancerBlockedWork{{
		Namespace: "ns", JobID: "j", Group: "g", JobVersion: 3, Priority: 70, Since: viewNow,
		State: "held", NodeID: "n1", NodeName: "node-1", HeldUntil: viewNow.Add(time.Hour), Reason: "why",
	}}, p.BlockedWork)
	must.Eq(t, 2, p.BlockedWorkDropped)
	p.BlockedWork[0].State = "changed"
	must.Eq(t, "held", r.Report("s").LastPass.BlockedWork[0].State)
}
