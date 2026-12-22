// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// roomForTwo stores a unit default x dc of three nodes, of which only prefix-1 is
// a candidate. No node has 1900 MHz free, and prefix-1 without its allocations has
// room for two works of 1900 MHz.
func (c *ctlHarness) roomForTwo(dc, prefix string) {
	c.t.Helper()
	c.cfg.MaxCandidateUtilization = 0.55
	c.addNodes(prefix, "default", dc, 3)
	job := c.addJob("job-"+prefix, inDatacenters(dc))
	c.addAlloc(prefix+"-a1", prefix+"-1", job, allocRes(1000, 100))
	c.addAlloc(prefix+"-b1", prefix+"-1", job, allocRes(1050, 100))
	c.addAlloc(prefix+"-a2", prefix+"-2", job, allocRes(2200, 100))
	c.addAlloc(prefix+"-a3", prefix+"-3", job, allocRes(2200, 100))
}

// skipOfUnit returns the skip of the unit default x dc itself.
func skipOfUnit(t *testing.T, st *Status, dc string) Skip {
	t.Helper()
	for _, s := range st.Skips {
		if s.NodeID == "" && s.Datacenter == dc {
			return s
		}
	}
	t.Fatalf("the unit %s has no skip: %+v", dc, st.Skips)
	return Skip{}
}

// TestReconcile_BlockedSameNode checks that two works that fit on one drained node
// together get one drain.
func TestReconcile_BlockedSameNode(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) *ctlHarness {
		c := newCtlHarness(t)
		c.cfg.Trigger, c.cfg.MaxConcurrentDrains = TriggerBlocked, 3
		c.roomForTwo("dc1", "a")
		c.roomForTwo("dc2", "b")
		return c
	}
	both := inDatacenters("dc1", "dc2")

	t.Run("the first one is held", func(t *testing.T) {
		c := setup(t)
		c.waits("first", 1900, 100, priority(90), both)
		c.waits("second", 1900, 100, both)
		c.start()
		c.pass()
		c.wantStarts("a-1")

		c.advance(time.Minute)
		st := c.pass()

		c.wantStarts("a-1")
		must.SliceEmpty(t, st.Plans)
		must.Eq(t, "fits_drained, a-1, the drain for default/first/first@0 makes room for it too", workStates(st)["second"])
		must.Eq(t, reasonNoBlockedWork, skipOfUnit(t, st, "dc2").Reason)

		// The clients did not end the stopped allocations yet.
		c.stopAlloc("a-a1")
		c.endAlloc("a-b1")
		c.advance(time.Minute)
		c.pass()
		c.wantStarts("a-1")

		c.endAlloc("a-a1")
		c.completeDrain("a-1")
		c.advance(time.Minute)
		st = c.pass()
		c.wantStarts("a-1")
		must.Eq(t, "fits_now, a-1, it fits on a node without a drain", workStates(st)["second"])

		// The first work is placed, and other work takes the rest.
		c.addAlloc("a-w1", "a-1", c.storedJob("first"), allocRes(1900, 100))
		c.addAlloc("a-t1", "a-1", c.addJob("taker"), allocRes(1500, 100))
		c.advance(time.Minute)
		c.pass()
		c.wantStarts("a-1", "b-1")
	})

	t.Run("in one pass", func(t *testing.T) {
		// The unit of the second work is planned first in one of the cases.
		for first, want := range map[string]string{"dc1": "a-1", "dc2": "b-1"} {
			for _, dryRun := range []bool{false, true} {
				c := setup(t)
				c.cfg.DryRun = dryRun
				second := map[string]string{"dc1": "dc2", "dc2": "dc1"}[first]
				c.waits("first", 1900, 100, priority(90), inDatacenters(first))
				c.waits("second", 1900, 100, both, func(j *structs.Job) {
					// The unit of the first work is asked about that one first.
					j.Datacenters = []string{"dc1", "dc2"}
				})
				c.start()

				st := c.pass()

				must.Len(t, 1, st.Plans)
				must.Eq(t, want, st.Plans[0].NodeName)
				must.Len(t, 1, c.pub.Of(structs.TypeRebalancePlanned))
				must.Eq(t, "fits_drained, "+want+", the drain for default/first/first@0 makes room for it too", workStates(st)["second"])
				skip := skipOfUnit(t, st, second)
				must.Eq(t, SkipKind("no_blocked_work"), skip.Kind)
				must.Eq(t, "default/second group second: the drain for default/first/first@0 makes room for it too", skip.Reason)
				if !dryRun {
					c.wantStarts(want)
				}
			}
		}
	})

	t.Run("a third work has no room there", func(t *testing.T) {
		c := setup(t)
		c.waits("first", 1900, 100, priority(90), both)
		c.waits("second", 3000, 100, both)
		c.start()
		c.pass()
		c.advance(time.Minute)
		c.pass()
		c.wantStarts("a-1", "b-1")
	})
}

// TestReconcile_BlockedGroupMoves checks that nothing is planned for a group that
// lost its allocation to a drain as long as that drain runs: it misses more than
// it will.
func TestReconcile_BlockedGroupMoves(t *testing.T) {
	ci.Parallel(t)

	c := twoWaitingUnits(t)
	c.cfg.MaxConcurrentDrains = 3
	c.waits("first", 3500, 500, priority(90), inDatacenters("dc1"))
	c.start()
	c.pass()
	c.wantStarts("a-1")

	c.stopAlloc("a-a1")
	a, err := c.store.AllocByID(nil, uid("a-a1"))
	must.NoError(t, err)
	job := c.updateJob(c.storedJob(a.JobID), inDatacenters("dc1", "dc2"))
	c.blockedEval(job, c.clock.Now(), failedGroups(a.TaskGroup))
	c.advance(time.Minute)
	st := c.pass()
	must.Eq(t, "not_checked, , a drain moves an allocation of its group", workStates(st)[a.JobID])

	c.endAlloc("a-a1")
	c.advance(time.Minute)
	st = c.pass()
	must.StrNotContains(t, workStates(st)[a.JobID], "a drain moves")
}

// TestCountedSimulation_BeginGroup checks that the start of the checks of a work
// counts by the allocations of its job.
func TestCountedSimulation_BeginGroup(t *testing.T) {
	ci.Parallel(t)

	for allocs, want := range map[int]int{0: 100, 10: 102, 1000: 350} {
		budget := newBudget(0, 0)
		sim := &countedSimulation{Simulation: &fakeSimulation{}, budget: budget}
		must.NoError(t, sim.BeginGroup(&BlockedWork{Allocs: allocs}))
		must.Eq(t, want, budget.unit)
	}
}

// TestReconcile_BlockedQuotaPlanned checks that of two works of one quota, which
// has room for one of them, only one is planned: in one pass, whichever unit is
// planned first, and in the passes after it.
func TestReconcile_BlockedQuotaPlanned(t *testing.T) {
	ci.Parallel(t)

	for first, nodes := range map[string][2]string{"dc1": {"a-1", "b-1"}, "dc2": {"b-1", "a-1"}} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, dry_run %t", first, dryRun), func(t *testing.T) {
				c := twoWaitingUnits(t)
				c.cfg.MaxConcurrentDrains, c.cfg.DryRun = 3, dryRun
				team := c.quotaOf(4000)
				second := map[string]string{"dc1": "dc2", "dc2": "dc1"}[first]
				c.waits("first", 3500, 500, team, priority(90), inDatacenters(first))
				c.waits("second", 3500, 500, team, inDatacenters(second))
				c.start()

				const reason = "quota: cpu exhausted (7000 > 4000)"
				for pass := range 3 {
					st := c.pass()
					at := must.Sprintf("pass %d", pass+1)

					skip := skipNode(st, nodes[1])
					must.Eq(t, KindBlockedWorkNoFit, skip.Kind, at)
					must.Eq(t, "team/second group second: "+reason, skip.Reason, at)
					must.Eq(t, "no_fit, , 1 nodes checked, "+reason+" (1)", workStates(st)["second"], at)
					must.Eq(t, dryRun || pass == 0, len(st.Plans) == 1, at)
					c.advance(time.Minute)
				}
				planned := c.pub.Of(structs.TypeRebalancePlanned)
				for _, ev := range planned {
					must.Eq(t, uid(nodes[0]), ev.NodeID)
				}
				if !dryRun {
					must.Len(t, 1, planned)
					c.wantStarts(nodes[0])
				}
			})
		}
	}
}

// TestRecheck_PromisedRoom checks that a start counts the room of the drains before
// it on the state as it is then: the plans were made of another one.
func TestRecheck_PromisedRoom(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, change func(c *ctlHarness)) *ctlHarness {
		c := twoWaitingUnits(t)
		c.cfg.MaxConcurrentDrains = 3
		team := c.quotaOf(8000)
		c.waits("first", 3500, 500, team, priority(90), inDatacenters("dc1"))
		c.waits("second", 3500, 500, team, inDatacenters("dc1", "dc2"))
		c.start()
		c.hookSimulation(func(check int32) {
			if check == 1 {
				change(c)
			}
		})
		return c
	}

	smaller := func(c *ctlHarness) {
		spec, err := c.store.QuotaSpecByName(nil, "q-8000")
		must.NoError(c.t, err)
		spec = spec.Copy()
		spec.Limits[0].RegionLimit.CPU = 4000
		spec.SetHash()
		must.NoError(c.t, c.store.UpsertQuotaSpecs(structs.MsgTypeTestSetup, c.next(), []*structs.QuotaSpec{spec}))
	}
	refused := func(t *testing.T, st *Status) {
		t.Helper()
		must.Len(t, 2, st.Plans)
		skip := skipNode(st, "b-1")
		must.Eq(t, KindBlockedWorkNoFit, skip.Kind)
		must.Eq(t, "not started: team/second group second does not fit any more: quota: cpu exhausted (7000 > 4000)", skip.Reason)
	}

	t.Run("the quota became smaller", func(t *testing.T) {
		c := setup(t, smaller)
		st := c.pass()
		c.wantStarts("a-1")
		refused(t, st)
	})

	t.Run("a start with an unknown outcome counts", func(t *testing.T) {
		c := setup(t, smaller)
		c.applier.fail = map[string]error{"StartDrain": errors.New("timeout")}
		snap, err := c.store.Snapshot()
		must.NoError(t, err)

		st, err := c.r.Reconcile(t.Context(), snap)

		must.ErrorContains(t, err, "timeout")
		c.wantStarts("a-1")
		refused(t, st)
		must.Eq(t, "the start of the drain failed: timeout", st.BlockedWork[0].Reason)
	})

	t.Run("a start that wrote nothing does not count", func(t *testing.T) {
		c := setup(t, smaller)
		c.applier.fail = map[string]error{"StartDrain": structs.ErrRebalanceDrainChanged}
		c.pass()
		c.wantStarts("a-1", "b-1")
	})

	t.Run("the drained node is not eligible yet", func(t *testing.T) {
		c := twoWaitingUnits(t)
		c.cfg.MaxConcurrentDrains = 1
		team := c.quotaOf(8000)
		c.waits("first", 3500, 500, team, priority(90), inDatacenters("dc1"))
		c.waits("second", 3500, 500, team, inDatacenters("dc2"))
		c.start()
		c.pass()
		c.wantStarts("a-1")
		c.endAlloc("a-a1")
		c.completeDrain("a-1")
		c.advance(time.Minute)
		c.applier.fail = map[string]error{"MarkEligible": errors.New("timeout")}
		c.hookSimulation(func(check int32) {
			if check == 1 {
				smaller(c)
			}
		})
		snap, err := c.store.Snapshot()
		must.NoError(t, err)

		st, err := c.r.Reconcile(t.Context(), snap)

		must.ErrorContains(t, err, "timeout")
		must.Len(t, 1, st.Plans)
		must.Eq(t, KindBlockedWorkNoFit, skipNode(st, "b-1").Kind)
		c.wantStarts("a-1")
	})

	// A node that is not made eligible again has no room to promise.
	for name, ineligible := range map[string]func(c *ctlHarness){
		"after its restore": func(c *ctlHarness) {
			c.completeDrain("a-1")
			c.pass()
			must.Len(c.t, 1, c.applier.CallsOf("MarkEligible"))
			c.advance(time.Second)
			c.setEligibility("a-1", structs.NodeSchedulingIneligible)
		},
		"during its drain": func(c *ctlHarness) {
			c.setEligibility("a-1", structs.NodeSchedulingIneligible)
			c.completeDrain("a-1")
			must.NotEq(c.t, "", c.node("a-1").RebalanceRestoreBlock())
		},
	} {
		run := func(t *testing.T, quota int, hook func(c *ctlHarness)) {
			c := twoWaitingUnits(t)
			c.cfg.MaxConcurrentDrains = 1
			team := c.quotaOf(quota)
			c.waits("first", 3500, 500, team, priority(90), inDatacenters("dc1"))
			second := c.waitingJob("second", 3500, 500, team, inDatacenters("dc2"))
			c.start()
			c.pass()
			c.wantStarts("a-1")
			c.advance(time.Minute)
			c.endAlloc("a-a1")
			ineligible(c)
			c.advance(time.Minute)
			c.blockedEval(second, c.clock.Now(), failedGroups("second"))
			if hook != nil {
				c.hookSimulation(func(check int32) {
					if check == 1 {
						hook(c)
					}
				})
			}

			st := c.pass()

			c.wantStarts("a-1", "b-1")
			must.Eq(t, "held, a-1, the node was drained for it, but is not eligible", workStates(st)["first"])
		}
		t.Run("the drained node was made ineligible "+name+", plan", func(t *testing.T) { run(t, 4000, nil) })
		t.Run("the drained node was made ineligible "+name+", recheck", func(t *testing.T) { run(t, 8000, smaller) })
	}

	t.Run("the drained node goes down during the pass", func(t *testing.T) {
		c := setup(t, func(c *ctlHarness) {
			smaller(c)
			c.setStatus("a-1", structs.NodeStatusDown)
		})
		c.pass()
		c.wantStarts("b-1")
	})

	t.Run("a held node goes down during the pass", func(t *testing.T) {
		c := twoWaitingUnits(t)
		team := c.quotaOf(8000)
		c.waits("first", 3500, 500, team, priority(90), inDatacenters("dc1"))
		second := c.waitingJob("second", 3500, 500, team, inDatacenters("dc2"))
		c.start()
		c.pass()
		c.wantStarts("a-1")
		c.advance(time.Minute)
		c.blockedEval(second, c.clock.Now(), failedGroups("second"))
		c.hookSimulation(func(check int32) {
			if check == 1 {
				smaller(c)
				c.setStatus("a-1", structs.NodeStatusDown)
			}
		})
		c.pass()
		c.wantStarts("a-1", "b-1")
	})

	t.Run("the first node became larger", func(t *testing.T) {
		c := setup(t, func(*ctlHarness) {})
		// While its drain starts: before that the work would fit without a drain.
		c.applier.during = map[string]func(){"StartDrain": func() {
			n := c.node("a-1").Copy()
			n.NodeResources.Cpu.CpuShares = 20_000
			must.NoError(c.t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.next(), n))
		}}
		st := c.pass()
		must.Len(t, 2, st.Plans)
		c.wantStarts("a-1")
		skip := skipNode(st, "b-1")
		must.Eq(t, KindStartChanged, skip.Kind)
		must.Eq(t, "not started: the drain for team/first/first@0 makes room for it too", skip.Reason)
	})
}

// TestReconcile_BlockedWindow checks that ten works that never fit do not hide the
// eleventh for ever.
func TestReconcile_BlockedWindow(t *testing.T) {
	ci.Parallel(t)

	// setup stores a unit with one candidate and 25 works, of which none fits any
	// node but those of fits.
	setup := func(t *testing.T, fits ...int) *ctlHarness {
		c := newCtlHarness(t)
		c.cfg.Trigger = TriggerBlocked
		c.fragmentedUnit("default", "dc1", "n", 1000)
		for i := range 25 {
			mut := []func(*structs.Job){nowhere}
			for _, fit := range fits {
				if fit == i {
					mut = nil
				}
			}
			c.waits(fmt.Sprintf("w-%02d", i), 3500, 500, mut...)
		}
		c.start()
		return c
	}
	// window returns the first and the last work after w-00 that st has checked.
	// w-00 must be checked in every pass.
	window := func(t *testing.T, st *Status) string {
		t.Helper()
		var checked []string
		for _, w := range st.BlockedWork {
			if w.State == "held" {
				continue
			}
			if w.State == "not_checked" {
				must.Eq(t, "a pass checks only 10 works of a unit, this one in another pass", w.Reason)
				continue
			}
			checked = append(checked, w.JobID)
		}
		must.Eq(t, "w-00", checked[0])
		return checked[1] + ".." + checked[len(checked)-1]
	}

	t.Run("it moves on and starts again", func(t *testing.T) {
		c := setup(t)
		for _, want := range []string{"w-01..w-09", "w-10..w-18", "w-19..w-24", "w-01..w-09", "w-10..w-18"} {
			must.Eq(t, want, window(t, c.pass()))
		}

		// A new leader begins with the first works.
		c.start()
		must.Eq(t, "w-01..w-09", window(t, c.pass()))
	})

	t.Run("the last work has its drain, and the first works come next", func(t *testing.T) {
		c := setup(t, 24)
		c.pass()
		c.pass()
		must.SliceEmpty(t, c.applier.Calls())
		st := c.pass()
		must.Len(t, 1, st.Plans)
		must.Eq(t, "default/w-24/w-24@0", st.Plans[0].Work.Key())
		c.wantStarts("n-1")

		c.advance(time.Minute)
		c.pass()
		c.endAlloc("n-a1")
		c.completeDrain("n-1")
		c.advance(time.Minute)
		c.addAlloc("n-w", "n-1", c.storedJob("w-24"), allocRes(3500, 500))
		must.Eq(t, "w-01..w-09", window(t, c.pass()))
	})

	t.Run("it waits for the turn of every candidate", func(t *testing.T) {
		c := setup(t)
		for i := 4; i <= 5; i++ {
			name := fmt.Sprintf("n-%d", i)
			c.addNode(name, "default", "dc1")
			c.addAlloc("a-"+name, name, c.addJob("small-"+name), allocRes(int64(1000+10*i), 500))
		}
		c.r.unitChecks = 1 // one candidate for each pass
		for i, want := range []string{"w-01..w-09", "w-01..w-09", "w-01..w-09", "w-10..w-18"} {
			must.Eq(t, want, window(t, c.pass()), must.Sprintf("pass %d", i+1))
		}
	})

	t.Run("a plan that is needless does not hold it", func(t *testing.T) {
		// The plan of dc2 for "later" is dropped in every pass: the drain of dc1
		// makes room for that work too, and does not start.
		c := newCtlHarness(t)
		c.cfg.Trigger, c.cfg.DryRun = TriggerBlocked, true
		c.roomForTwo("dc1", "a")
		c.roomForTwo("dc2", "b")
		c.waits("first", 1900, 100, priority(90), inDatacenters("dc1"))
		for i := range 11 {
			c.waits(fmt.Sprintf("n-%02d", i), 1900, 100, nowhere, inDatacenters("dc2"))
		}
		c.waits("later", 1900, 100, priority(80), inDatacenters("dc1", "dc2"))
		c.start()
		for i, want := range []string{"n-10", "n-00", "n-10"} {
			st := c.pass()
			must.Len(t, 1, st.Plans)
			must.StrContains(t, workStates(st)["later"], "fits_drained")
			must.Eq(t, "not_checked, , a pass checks only 10 works of a unit, this one in another pass",
				workStates(st)[want], must.Sprintf("pass %d", i+1))
		}
	})

	t.Run("it stays while there is a plan", func(t *testing.T) {
		c := setup(t, 12)
		c.operatorDrainElsewhere()
		for i, want := range []string{"w-01..w-09", "w-10..w-18", "w-10..w-18", "w-10..w-18"} {
			st := c.pass()
			must.Eq(t, i > 0, len(st.Plans) == 1)
			if i == 0 {
				must.Eq(t, want, window(t, st))
				continue
			}
			must.Eq(t, "default/w-12/w-12@0", st.Plans[0].Work.Key())
		}
	})
}

// operatorDrainElsewhere drains a node of another pool, which takes the only slot
// of max_concurrent_drains.
func (c *ctlHarness) operatorDrainElsewhere() {
	c.t.Helper()
	c.addNode("o-1", "other", "dc1")
	c.operatorDrain("o-1", "ops", nil)
}

// TestReconcile_BlockedLaterWorkTurns checks that a candidate with a plan for a
// later work does not keep the others from their turn when it uses up the unit in
// every pass, and its drain cannot start.
func TestReconcile_BlockedLaterWorkTurns(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	c.fragmentedUnit("default", "dc1", "n", 1000)
	small := c.addJob("small")
	for i := 4; i <= 5; i++ {
		name := fmt.Sprintf("n-%d", i)
		c.addNode(name, "default", "dc1")
		c.addAlloc("a-"+name, name, small, allocRes(int64(1000+10*i), 500))
	}
	c.waits("first", 3500, 500, priority(90), onNode("n-5"))
	c.waits("second", 3500, 500)
	c.operatorDrainElsewhere()
	c.start()
	c.r.unitChecks = 1 // one candidate for each pass

	for i, want := range []string{"second on n-1", "second on n-4", "first on n-5", "first on n-5"} {
		st := c.pass()
		at := must.Sprintf("pass %d, skips: %+v", i+1, st.Skips)
		must.Len(t, 1, st.Plans, at)
		must.Eq(t, want, st.Plans[0].Work.JobID+" on "+st.Plans[0].NodeName, at)
	}
}
