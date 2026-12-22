// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
)

// waitingJob stores a job with the ID id that misses the only allocation of its
// group, which has the name of the job and asks for cpu and mem, changed by mut.
// No evaluation is stored.
func (h *viewHarness) waitingJob(id string, cpu, mem int, mut ...func(*structs.Job)) *structs.Job {
	h.t.Helper()
	return h.addJob(id, append([]func(*structs.Job){func(j *structs.Job) {
		j.Update = structs.UpdateStrategy{}
		tg := j.TaskGroups[0]
		tg.Name, tg.Count, tg.Update = id, 1, nil
		tg.Tasks[0].Resources.CPU, tg.Tasks[0].Resources.MemoryMB = cpu, mem
	}}, mut...)...)
}

// waits stores a waitingJob with its blocked evaluation, created at the time of
// the clock.
func (c *ctlHarness) waits(id string, cpu, mem int, mut ...func(*structs.Job)) *structs.Job {
	c.t.Helper()
	job := c.waitingJob(id, cpu, mem, mut...)
	c.blockedEval(job, c.clock.Now(), failedGroups(id))
	return job
}

// failedGroups makes an evaluation name the groups it could not place.
func failedGroups(groups ...string) func(*structs.Evaluation) {
	return func(e *structs.Evaluation) {
		e.FailedTGAllocs = map[string]*structs.AllocMetric{}
		for _, g := range groups {
			e.FailedTGAllocs[g] = &structs.AllocMetric{}
		}
	}
}

// onNode constrains the group of a job to the node named name.
func onNode(name string) func(*structs.Job) {
	return func(j *structs.Job) {
		j.Constraints = append(j.Constraints, &structs.Constraint{
			LTarget: "${node.unique.name}", RTarget: name, Operand: "=",
		})
	}
}

// priority sets the priority of a job.
func priority(p int) func(*structs.Job) { return func(j *structs.Job) { j.Priority = p } }

// quotaOf stores a namespace with a quota of cpu MHz and returns what puts a job
// into it.
func (h *viewHarness) quotaOf(cpu int) func(*structs.Job) {
	h.t.Helper()
	spec := &structs.QuotaSpec{Name: fmt.Sprintf("q-%d", cpu), Limits: []*structs.QuotaLimit{{
		Region: "global", RegionLimit: &structs.Resources{CPU: cpu},
	}}}
	spec.Canonicalize()
	spec.SetHash()
	must.NoError(h.t, h.store.UpsertQuotaSpecs(structs.MsgTypeTestSetup, h.next(), []*structs.QuotaSpec{spec}))
	ns := mock.Namespace()
	ns.Name, ns.Quota = "team", spec.Name
	must.NoError(h.t, h.store.UpsertNamespaces(h.next(), []*structs.Namespace{ns}))
	return func(j *structs.Job) { j.Namespace = ns.Name }
}

// workKeys returns the keys of works, in their order.
func workKeys(works []*BlockedWork) []string {
	keys := make([]string, 0, len(works))
	for _, w := range works {
		keys = append(keys, w.Key())
	}
	return keys
}

func TestBuildView_Blocked(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) *ctlHarness {
		c := newCtlHarness(t)
		c.cfg.Trigger = TriggerBlocked
		return c
	}

	t.Run("the fields", func(t *testing.T) {
		c := setup(t)
		job := c.waitingJob("big", 3500, 500, priority(70), func(j *structs.Job) { j.Datacenters = []string{"dc1", "dc2"} })
		job = c.updateJob(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = 3600 })
		c.blockedEval(job, viewNow.Add(-time.Minute), failedGroups("big"))
		c.addAlloc("n-b1", "n-1", job, allocRes(10, 10))
		c.addAlloc("n-b2", "n-1", job, allocRes(10, 10))

		must.Eq(t, []*BlockedWork{{
			Namespace: "default", JobID: "big", Group: "big", JobVersion: 1, JobCreateIndex: job.CreateIndex, Priority: 70,
			Since: viewNow.Add(-time.Minute), NodePool: "default", Datacenters: []string{"dc1", "dc2"},
			Ask: Resources{CPU: 3600, MemoryMB: 500}, Allocs: 2,
		}}, c.view().Blocked)
	})

	t.Run("the order", func(t *testing.T) {
		c := setup(t)
		for _, w := range []struct {
			id       string
			priority int
			since    time.Duration
		}{
			{"b-old", 50, time.Hour}, {"c-low", 10, 9 * time.Hour}, {"a-new", 50, time.Minute},
			{"z-high", 90, time.Second}, {"d-same", 50, time.Minute},
		} {
			c.blockedEval(c.waitingJob(w.id, 3500, 500, priority(w.priority)), viewNow.Add(-w.since), failedGroups(w.id))
		}

		for range 20 {
			must.Eq(t, []string{
				"default/z-high/z-high@0", "default/b-old/b-old@0", "default/a-new/a-new@0",
				"default/d-same/d-same@0", "default/c-low/c-low@0",
			}, workKeys(c.view().Blocked))
		}
	})

	t.Run("two groups of one evaluation", func(t *testing.T) {
		c := setup(t)
		job := c.waitingJob("app", 3500, 500, func(j *structs.Job) {
			db := j.TaskGroups[0].Copy()
			db.Name = "db"
			j.TaskGroups = append(j.TaskGroups, db)
		})
		c.blockedEval(job, viewNow, failedGroups("db", "app"))

		must.Eq(t, []string{"default/app/app@0", "default/app/db@0"}, workKeys(c.view().Blocked))
	})

	t.Run("two evaluations of one group count once, since the older one", func(t *testing.T) {
		c := setup(t)
		job := c.waitingJob("big", 3500, 500)
		for _, since := range []time.Duration{time.Minute, time.Hour, time.Second} {
			c.blockedEval(job, viewNow.Add(-since), failedGroups("big"))
		}

		works := c.view().Blocked
		must.Len(t, 1, works)
		must.Eq(t, viewNow.Add(-time.Hour), works[0].Since)
	})

	// Every row is an evaluation whose group no drain makes room for.
	for _, tc := range []struct {
		name string
		job  func(*structs.Job)
		eval func(*structs.Evaluation)
		then func(*ctlHarness, *structs.Job)
	}{
		{name: "a system job", job: func(j *structs.Job) { j.Type = structs.JobTypeSystem }, eval: func(e *structs.Evaluation) { e.Type = structs.JobTypeSystem }},
		{name: "a sysbatch job", job: func(j *structs.Job) { j.Type = structs.JobTypeSysBatch }, eval: func(e *structs.Evaluation) { e.Type = structs.JobTypeSysBatch }},
		{name: "a stopped job", job: func(j *structs.Job) { j.Stop = true }},
		{name: "a count of zero", job: func(j *structs.Job) { j.TaskGroups[0].Count = 0 }},
		{name: "a group that is gone", eval: failedGroups("other")},
		{name: "no failed group", eval: func(e *structs.Evaluation) { e.FailedTGAllocs = nil }},
		{name: "a pending evaluation", eval: func(e *structs.Evaluation) { e.Status = structs.EvalStatusPending }},
		{name: "a job that is gone", then: func(c *ctlHarness, j *structs.Job) {
			must.NoError(c.t, c.store.DeleteJob(c.next(), j.Namespace, j.ID))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := setup(t)
			c.waits("control", 3500, 500, func(j *structs.Job) { j.Type = structs.JobTypeBatch })
			evals, err := c.store.EvalsByJob(nil, structs.DefaultNamespace, "control")
			must.NoError(t, err)
			must.Len(t, 1, evals)
			mut := tc.job
			if mut == nil {
				mut = func(*structs.Job) {}
			}
			job := c.waitingJob("big", 3500, 500, mut)
			c.blockedEval(job, viewNow, failedGroups("big"), func(e *structs.Evaluation) {
				if tc.eval != nil {
					tc.eval(e)
				}
			})
			if tc.then != nil {
				tc.then(c, job)
			}

			must.Eq(t, []string{"default/control/control@0"}, workKeys(c.view().Blocked))
		})
	}
}

// countingState counts the reads of all evaluations, which fail with err.
type countingState struct {
	StateReader
	evals int
	err   error
}

func (s *countingState) Evals(ws memdb.WatchSet, sort state.SortOption) (memdb.ResultIterator, error) {
	s.evals++
	if s.err != nil {
		return nil, s.err
	}
	return s.StateReader.Evals(ws, sort)
}

// TestBuildView_BlockedNotRead checks that the evaluations are read for the
// trigger only.
func TestBuildView_BlockedNotRead(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.waits("big", 3500, 500)
	for trigger, reads := range map[string]int{TriggerFragmentation: 0, TriggerBlocked: 1} {
		c.cfg.Trigger = trigger
		s := &countingState{StateReader: c.store}

		v, err := BuildView(t.Context(), s, c.cfg, viewNow)

		must.NoError(t, err)
		must.Eq(t, reads, s.evals)
		must.Len(t, reads, v.Blocked)
	}

	c.cfg.Trigger = TriggerBlocked
	broken := errors.New("broken")
	_, err := BuildView(t.Context(), &countingState{StateReader: c.store, err: broken}, c.cfg, viewNow)
	must.ErrorIs(t, err, broken)
}

// blockedCase is a unit default x dc1 with the trigger "blocked": n-1, with
// 2900 MHz free of 3900 MHz, is the only candidate, and n-2 and n-3 have
// 2200 MHz free each (ctlHarness.fragmentedUnit).
type blockedCase struct {
	name  string
	setup func(c *ctlHarness)

	// node and work are the plan, "" for none.
	node, work string

	// skip is the kind and the text of the skip of n-1, or of the unit with
	// onUnit.
	skip   Refusal
	onUnit bool
}

var blockedCases = []blockedCase{
	{
		name:   "no work",
		setup:  func(*ctlHarness) {},
		skip:   Refusal{KindNoBlockedWork, reasonNoBlockedWork},
		onUnit: true,
	},
	{
		name:  "fits after the drain",
		setup: func(c *ctlHarness) { c.waits("big", 3500, 500) },
		node:  "n-1", work: "default/big/big@0",
	},
	{
		name:   "fits already",
		setup:  func(c *ctlHarness) { c.waits("big", 2800, 500) },
		skip:   Refusal{KindNoBlockedWork, reasonNoBlockedWork},
		onUnit: true,
	},
	{
		name: "fits a node already that is no candidate",
		setup: func(c *ctlHarness) {
			c.addNode("n-4", "default", "dc1", func(n *structs.Node) { n.Meta[structs.NodeMetaRebalanceProtect] = "true" })
			c.waits("big", 3500, 500)
		},
		skip:   Refusal{KindNoBlockedWork, reasonNoBlockedWork},
		onUnit: true,
	},
	{
		name:  "larger than a node",
		setup: func(c *ctlHarness) { c.waits("big", 100, 9000) },
		skip:  Refusal{KindBlockedWorkNoFit, "default/big group big: memory"},
	},
	{
		name:  "a constraint",
		setup: func(c *ctlHarness) { c.waits("big", 3500, 500, nowhere) },
		skip:  Refusal{KindBlockedWorkNoFit, "default/big group big: ${meta.rack} = none"},
	},
	{
		name:  "a constraint to a node with other work",
		setup: func(c *ctlHarness) { c.waits("big", 3500, 500, onNode("n-2")) },
		skip:  Refusal{KindBlockedWorkNoFit, "default/big group big: ${node.unique.name} = n-2"},
	},
	{
		name: "a missing driver",
		setup: func(c *ctlHarness) {
			c.waits("big", 3500, 500, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Driver = "none" })
		},
		skip: Refusal{KindBlockedWorkNoFit, "default/big group big: missing drivers"},
	},
	{
		name:  "its quota",
		setup: func(c *ctlHarness) { c.waits("big", 3500, 500, c.quotaOf(3000)) },
		skip:  Refusal{KindBlockedWorkNoFit, "team/big group big: quota: cpu exhausted (3500 > 3000)"},
	},
	{
		name: "a quota that the moved work keeps using",
		setup: func(c *ctlHarness) {
			team := c.quotaOf(4000)
			c.addAlloc("n-a4", "n-1", c.addJob("small", team), allocRes(550, 100))
			c.waits("big", 3500, 500, team)
		},
		skip: Refusal{KindBlockedWorkNoFit, "team/big group big: quota: cpu exhausted (4050 > 4000)"},
	},
	{
		// Vacated, n-1 has room and the quota too. The replacement runs the
		// new version, which needs 500 MHz more.
		name: "a quota that the moves use up",
		setup: func(c *ctlHarness) {
			team := c.quotaOf(4500)
			small := c.addJob("small", team, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = 500 })
			c.addAlloc("n-a4", "n-1", small, allocRes(500, 100))
			c.updateJob(small, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = 1100 })
			c.waits("big", 3500, 500, team)
		},
		skip: Refusal{KindBlockedWorkNoFit, "team/big group big: quota: cpu exhausted (4600 > 4500)"},
	},
	{
		name: "another datacenter",
		setup: func(c *ctlHarness) {
			c.waits("big", 3500, 500, func(j *structs.Job) { j.Datacenters = []string{"dc2"} })
		},
		skip:   Refusal{KindNoBlockedWork, reasonNoBlockedWork},
		onUnit: true,
	},
	{
		name: "another pool",
		setup: func(c *ctlHarness) {
			c.addNode("o-1", "other", "dc1", func(n *structs.Node) { n.SchedulingEligibility = structs.NodeSchedulingIneligible })
			c.waits("big", 3500, 500, func(j *structs.Job) { j.NodePool = "other" })
		},
		skip:   Refusal{KindNoBlockedWork, reasonNoBlockedWork},
		onUnit: true,
	},
	{
		name: "a job of the pool all",
		setup: func(c *ctlHarness) {
			c.waits("big", 3500, 500, func(j *structs.Job) { j.NodePool = structs.NodePoolAll })
		},
		node: "n-1", work: "default/big/big@0",
	},
	{
		name:  "a batch job",
		setup: func(c *ctlHarness) { c.waits("big", 3500, 500, func(j *structs.Job) { j.Type = structs.JobTypeBatch }) },
		node:  "n-1", work: "default/big/big@0",
	},
	{
		name: "only the second work can be served",
		setup: func(c *ctlHarness) {
			c.waits("first", 3500, 500, priority(90), nowhere)
			c.waits("second", 3500, 500)
		},
		node: "n-1", work: "default/second/second@0",
	},
	{
		// n-4 has more to move than n-1, so it is tried after it.
		name: "the higher priority wins over the less used candidate",
		setup: func(c *ctlHarness) {
			c.addNode("n-4", "default", "dc1")
			c.addAlloc("n-a4", "n-4", c.addJob("small"), allocRes(1100, 600))
			c.waits("second", 3500, 500)
			c.waits("first", 3500, 500, priority(90), onNode("n-4"))
		},
		node: "n-4", work: "default/first/first@0",
	},
	{
		name: "the earlier candidate of two for the same work",
		setup: func(c *ctlHarness) {
			c.addNode("n-4", "default", "dc1")
			c.addAlloc("n-a4", "n-4", c.addJob("small"), allocRes(1100, 600))
			c.waits("first", 3500, 500, priority(90), nowhere)
			c.waits("second", 3500, 500)
		},
		node: "n-1", work: "default/second/second@0",
	},
	{
		name: "work of a higher priority would move",
		setup: func(c *ctlHarness) {
			// The allocation runs the version before, with the priority 50.
			c.updateJob(c.storedJob("job-n"), priority(60))
			c.waits("big", 3500, 500)
			c.waits("lowest", 3500, 500, priority(40))
		},
		skip: Refusal{"blocked_work_priority", "default/job-n has priority 60, above the priority 50 of the blocked work default/big/big@0"},
	},
	{
		name: "the highest priority of the node counts",
		setup: func(c *ctlHarness) {
			c.addAlloc("n-h1", "n-1", c.addJob("higher", priority(70)), allocRes(10, 10))
			c.addAlloc("n-h2", "n-1", c.addJob("highest", priority(80)), allocRes(10, 10))
			c.waits("big", 3500, 500, priority(75))
		},
		skip: Refusal{"blocked_work_priority", "default/highest has priority 80, above the priority 75 of the blocked work default/big/big@0"},
	},
	{
		name: "work of the same priority would move",
		setup: func(c *ctlHarness) {
			c.updateJob(c.storedJob("job-n"), priority(60))
			c.waits("big", 3500, 500, priority(60))
		},
		node: "n-1", work: "default/big/big@0",
	},
	{
		name: "work of a lower priority would move",
		setup: func(c *ctlHarness) {
			c.updateJob(c.storedJob("job-n"), priority(60))
			c.waits("big", 3500, 500, priority(61))
		},
		node: "n-1", work: "default/big/big@0",
	},
	{
		name: "work of a higher priority stays",
		setup: func(c *ctlHarness) {
			sys := c.addJob("sys", priority(100), func(j *structs.Job) { j.Type = structs.JobTypeSystem })
			c.addAlloc("n-s1", "n-1", sys, allocRes(10, 10))
			c.waits("big", 3500, 500)
		},
		node: "n-1", work: "default/big/big@0",
	},
	{
		name: "only the work of the higher priority may be served",
		setup: func(c *ctlHarness) {
			c.updateJob(c.storedJob("job-n"), priority(60))
			c.waits("high", 3500, 500, priority(70), nowhere)
			c.waits("low", 3500, 500)
		},
		skip: Refusal{KindBlockedWorkNoFit, "default/high group high: ${meta.rack} = none"},
	},
	{
		name: "the loss of score still refuses",
		setup: func(c *ctlHarness) {
			c.updateJob(c.storedJob("job-n"), prefersNode("n-1"))
			c.waits("big", 3500, 500)
		},
		skip: Refusal{Kind: KindScoreLoss},
	},
	{
		name: "the utilization of the candidate still counts",
		setup: func(c *ctlHarness) {
			c.cfg.MaxCandidateUtilization = 0.1
			c.waits("big", 3500, 500)
		},
		skip: Refusal{KindUtilization, "utilization 0.26 above max_candidate_utilization 0.10"},
	},
	{
		name: "neither the threshold nor the improvement counts",
		setup: func(c *ctlHarness) {
			c.cfg.FragmentationThreshold, c.cfg.MinImprovement = 1, 1
			c.waits("big", 3500, 500)
		},
		node: "n-1", work: "default/big/big@0",
	},
	{
		name: "the tenth work",
		setup: func(c *ctlHarness) {
			for i := range maxUnitWork - 1 {
				c.waits(fmt.Sprintf("high-%d", i), 3500, 500, priority(90), nowhere)
			}
			c.waits("big", 3500, 500)
		},
		node: "n-1", work: "default/big/big@0",
	},
	{
		name: "more than ten works",
		setup: func(c *ctlHarness) {
			for i := range maxUnitWork {
				c.waits(fmt.Sprintf("high-%d", i), 3500, 500, priority(90), nowhere)
			}
			c.waits("big", 3500, 500)
		},
		skip: Refusal{KindBlockedWorkNoFit, "default/high-0 group high-0: ${meta.rack} = none"},
	},
	{
		name: "the works of other units do not count among the ten",
		setup: func(c *ctlHarness) {
			for i := range maxUnitWork {
				c.waits(fmt.Sprintf("high-%d", i), 3500, 500, priority(90), func(j *structs.Job) { j.Datacenters = []string{"dc2"} })
			}
			c.waits("big", 3500, 500)
		},
		node: "n-1", work: "default/big/big@0",
	},
	{
		// The evaluation is stale: the group has its allocation.
		name: "nothing is missing",
		setup: func(c *ctlHarness) {
			big := c.waits("big", 3500, 500)
			c.addNode("x-1", "default", "dc2")
			c.addAlloc("x-a1", "x-1", big)
		},
		skip:   Refusal{KindNoBlockedWork, reasonNoBlockedWork},
		onUnit: true,
	},
	{
		name: "a version that is not placed yet",
		setup: func(c *ctlHarness) {
			c.deployment(c.waits("big", 3500, 500), structs.DeploymentStatusFailed, func(d *structs.Deployment) {
				d.TaskGroups = map[string]*structs.DeploymentState{"big": {DesiredCanaries: 1, DesiredTotal: 1}}
			})
		},
		skip:   Refusal{KindNoBlockedWork, reasonNoBlockedWork},
		onUnit: true,
	},
	{
		name: "the group of the candidate",
		setup: func(c *ctlHarness) {
			c.blockedEval(c.storedJob("job-n"), viewNow, failedGroups("web"))
			c.waits("big", 3500, 500)
		},
		skip: Refusal{KindBlockedGroup, "not a candidate: group default/job-n/web is blocked: its replacement would not be tried"},
	},
}

// blockedUnit stores the unit of tc and returns its view with the planner of a
// pass, without a budget.
func blockedUnit(t *testing.T, tc blockedCase) (*View, *Planner) {
	t.Helper()
	c := newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	c.fragmentedUnit("default", "dc1", "n", 1000)
	tc.setup(c)
	return c.planning()
}

// planning returns the view of the store and the planner of a pass, without a
// budget.
func (c *ctlHarness) planning() (*View, *Planner) {
	c.t.Helper()
	snap, err := c.store.Snapshot()
	must.NoError(c.t, err)
	v, err := BuildView(c.t.Context(), snap, c.cfg, viewNow)
	must.NoError(c.t, err)
	return v, &Planner{
		Config: c.cfg, Blocked: v.Blocked, Free: newFreeRoom(v.Schedulable),
		NewSimulation: func() Simulation { return newPlacementSimulation(hclog.NewNullLogger(), snap) },
	}
}

func TestPlanner_Blocked(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			v, p := blockedUnit(t, tc)
			u := v.Units[0]

			plan, skips := mustPlan(t, p, u)

			if tc.node != "" {
				must.NotNil(t, plan, must.Sprintf("skips: %+v", skips))
				must.Eq(t, tc.node, plan.NodeName)
				must.Eq(t, tc.work, plan.Work.Key())
				must.Eq(t, Fragmentation(u.Nodes), plan.Before)
				must.NotEq(t, plan.Before, plan.After)
				must.Eq(t, Growth(LargestFree(u.Nodes), viewNode(t, v, tc.node)), plan.Improvement)
				must.Positive(t, len(plan.Moves))
				same, refusal := mustEvaluate(t, p, u, viewNode(t, v, tc.node))
				must.False(t, refusal.Refused(), must.Sprint(refusal))
				must.Eq(t, tc.work, same.Work.Key())
				return
			}
			must.Nil(t, plan)
			if tc.onUnit {
				must.Eq(t, []Skip{{NodePool: "default", Datacenter: "dc1", Kind: tc.skip.Kind, Reason: tc.skip.Reason}}, skips)
				return
			}
			for _, s := range skips {
				if s.NodeName != "n-1" {
					continue
				}
				must.Eq(t, tc.skip.Kind, s.Kind)
				if tc.skip.Reason != "" {
					must.Eq(t, tc.skip.Reason, s.Reason)
				}
				// Evaluate does not check the candidacy.
				n := viewNode(t, v, "n-1")
				if kind, _ := p.candidacy(n); kind == "" {
					_, refusal := mustEvaluate(t, p, u, n)
					must.Eq(t, Refusal{s.Kind, s.Reason}, refusal)
				}
				return
			}
			t.Fatalf("n-1 has no skip: %+v", skips)
		})
	}
}

// TestPlanner_BlockedHeld checks that work that is held is left out, and does
// not count among the works that are checked.
func TestPlanner_BlockedHeld(t *testing.T) {
	ci.Parallel(t)

	v, p := blockedUnit(t, blockedCase{setup: func(c *ctlHarness) {
		for i := range maxUnitWork {
			c.waits(fmt.Sprintf("held-%d", i), 3500, 500, priority(90))
		}
		c.waits("big", 3500, 500)
	}})
	for _, w := range v.Blocked[:maxUnitWork] {
		w.HeldUntil, w.HeldBy = viewNow.Add(time.Hour), uid("n-9")
	}

	plan, _ := mustPlan(t, p, v.Units[0])
	must.NotNil(t, plan)
	must.Eq(t, "default/big/big@0", plan.Work.Key())

	v.Blocked[maxUnitWork].HeldUntil = viewNow.Add(time.Hour)
	plan, skips := mustPlan(t, p, v.Units[0])
	must.Nil(t, plan)
	must.Len(t, 1, skips)
	must.Eq(t, KindNoBlockedWork, skips[0].Kind)
}

// TestPlanner_BlockedRegionScope checks that a unit over all datacenters takes
// the work of any of them, and that the work decides about the node.
func TestPlanner_BlockedRegionScope(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger, c.cfg.Scope = TriggerBlocked, ScopeRegion
	c.fragmentedUnit("default", "dc1", "a", 1000)
	c.fragmentedUnit("default", "dc2", "b", 1100)
	c.waits("big", 3500, 500, func(j *structs.Job) { j.Datacenters = []string{"dc2"} })
	v, p := c.planning()

	plan, skips := mustPlan(t, p, v.Units[0])

	must.NotNil(t, plan, must.Sprintf("skips: %+v", skips))
	must.Eq(t, "b-1", plan.NodeName, must.Sprint("a-1 is less used"))
	last := skips[len(skips)-1]
	must.Eq(t, "a-1", last.NodeName)
	must.Eq(t, "default/big group big: node is not in a datacenter of the job", last.Reason)
}

func TestPlanner_BlockedDeterministic(t *testing.T) {
	ci.Parallel(t)

	setup := func(c *ctlHarness) {
		for i := 4; i <= 6; i++ {
			name := fmt.Sprintf("n-%d", i)
			c.addNode(name, "default", "dc1")
			c.addAlloc("n-a"+name, name, c.addJob("small-"+name), allocRes(int64(900+50*i), 600))
		}
		c.waits("nowhere", 3500, 500, priority(90), nowhere)
		c.waits("on-5", 3500, 500, priority(80), onNode("n-5"))
		c.waits("on-6", 3500, 500, priority(80), onNode("n-6"))
		c.waits("any", 3500, 500, priority(70))
	}
	v, p := blockedUnit(t, blockedCase{setup: setup})
	want, wantSkips := mustPlan(t, p, v.Units[0])
	must.NotNil(t, want)
	must.Eq(t, "default/on-5/on-5@0", want.Work.Key())

	for range 50 {
		c := newCtlHarness(t)
		c.cfg.Trigger = TriggerBlocked
		c.fragmentedUnit("default", "dc1", "n", 1000)
		setup(c)
		v, p := c.planning()

		plan, skips := mustPlan(t, p, v.Units[0])

		must.Eq(t, want, plan)
		must.Eq(t, wantSkips, skips)
	}
}

// TestPlanner_EvaluateAgreesWithPlan checks that Evaluate gives the answer of
// Plan for each candidate alone.
func TestPlanner_EvaluateAgreesWithPlan(t *testing.T) {
	ci.Parallel(t)

	for _, trigger := range []string{TriggerFragmentation, TriggerBlocked} {
		plans, refused := 0, 0
		for _, tc := range blockedCases {
			v, p := blockedUnit(t, tc)
			p.Config.Trigger = trigger
			u := v.Units[0]
			plan, skips := mustPlan(t, p, u)
			at := must.Sprintf("trigger %s, %s", trigger, tc.name)

			if plan != nil {
				plans++
				got, refusal := mustEvaluate(t, p, u, viewNode(t, v, plan.NodeName))
				must.False(t, refusal.Refused(), at)
				must.Eq(t, plan, got, at)
				must.True(t, plan.Work == got.Work, at)
			}
			for _, s := range skips {
				if s.NodeID == "" {
					// No node of the unit is worth a drain then.
					for _, n := range u.Nodes {
						if kind, _ := p.candidacy(n); kind != "" {
							continue
						}
						_, refusal := mustEvaluate(t, p, u, n)
						must.Eq(t, trigger == TriggerBlocked, refusal.Kind == KindNoBlockedWork, at)
					}
					continue
				}
				if !s.Simulated && s.Kind != KindLowImprovement {
					continue // the candidacy, which Evaluate leaves to its caller
				}
				refused++
				_, refusal := mustEvaluate(t, p, u, viewNode(t, v, s.NodeName))
				must.Eq(t, Refusal{s.Kind, s.Reason}, refusal, at)
			}
		}
		must.Positive(t, plans)
		must.Positive(t, refused)
	}
}

// TestEvaluate_BlockedIgnoresTheGrowth checks a drain that makes the largest free
// block of CPU smaller: the trigger "fragmentation" refuses it, and work that
// waits is worth it.
func TestEvaluate_BlockedIgnoresTheGrowth(t *testing.T) {
	ci.Parallel(t)

	u := growsUnit()
	p := (&fakeSimulation{}).use(testPlanner(func(c *Config) { c.MinImprovement = 0 }))
	_, refusal := mustEvaluate(t, p, u, u.Nodes[3])
	must.Eq(t, KindWouldGrow, refusal.Kind)

	work := &BlockedWork{Namespace: "default", JobID: "big", Group: "big", Datacenters: []string{"dc1"}}
	p = roomAfterDrain(testPlanner(func(c *Config) { c.Trigger = TriggerBlocked }), "n4")
	p.Blocked = []*BlockedWork{work}
	plan, refusal := mustEvaluate(t, p, u, u.Nodes[3])
	must.False(t, refusal.Refused(), must.Sprint(refusal.Reason))
	must.True(t, plan.Work == work)

	// Without the scheduler nothing is known about the work.
	p.NewSimulation = nil
	plan, refusal = mustEvaluate(t, p, u, u.Nodes[3])
	must.Nil(t, plan)
	must.Eq(t, KindNoBlockedWork, refusal.Kind)
	plan, _ = mustPlan(t, p, u)
	must.Nil(t, plan)
}

// roomAfterDrain gives p simulations where work fits only the nodes named, and
// each only when its allocations left it, and everything else fits everywhere.
func roomAfterDrain(p *Planner, nodes ...string) *Planner {
	p.NewSimulation = func() Simulation {
		f := &fakeSimulation{}
		f.refuse = func(id, node string) string {
			if !strings.Contains(id, "@") {
				return ""
			}
			for _, n := range nodes {
				if n == node && len(f.vacated)+len(f.placed) > 0 {
					return ""
				}
			}
			return "memory"
		}
		return f
	}
	return p
}

// TestPlan_BlockedBudget checks what the checks of blocked work count, and that
// a budget they use up leaves the first candidate its turn.
func TestPlan_BlockedBudget(t *testing.T) {
	ci.Parallel(t)

	works := func(n int) []*BlockedWork {
		var out []*BlockedWork
		for i := range n {
			out = append(out, &BlockedWork{
				Namespace: "default", JobID: fmt.Sprintf("big-%d", i), Group: "big", Datacenters: []string{"dc1"},
			})
		}
		return out
	}
	planner := func(work, unitLimit int, room ...string) *Planner {
		p := roomAfterDrain(testPlanner(func(c *Config) { c.Trigger = TriggerBlocked }), room...)
		p.Blocked = works(work)
		p.Budget = newBudget(unitLimit, 0)
		return p
	}

	// In twoCandidates each candidate has two allocations and four targets.
	const drain = 2 * (beginChecks + 4 + beginChecks)
	const onOne = beginChecks + 1
	const onAll = beginChecks + 5

	t.Run("a plan", func(t *testing.T) {
		p := planner(2, 0, "n4")
		plan, _ := mustPlan(t, p, twoCandidates())
		must.NotNil(t, plan)
		must.Eq(t, 2*onAll+2*onOne+drain+onOne, p.Budget.pass)
	})

	t.Run("no candidate has room", func(t *testing.T) {
		p := planner(2, 0)
		plan, skips := mustPlan(t, p, twoCandidates())
		must.Nil(t, plan)
		must.Eq(t, 2*onAll+2*2*onOne, p.Budget.pass, must.Sprint("no drain is simulated"))
		must.Eq(t, KindBlockedWorkNoFit, skips[len(skips)-1].Kind)
		must.True(t, skips[len(skips)-1].Simulated)
	})

	t.Run("the check of the works reaches the limit", func(t *testing.T) {
		p := planner(3, 1)
		plan, skips := mustPlan(t, p, twoCandidates())
		must.Nil(t, plan)
		last := skips[len(skips)-2:]
		must.Eq(t, "n4", last[0].NodeID)
		must.Eq(t, KindBlockedWorkNoFit, last[0].Kind)
		must.Eq(t, "n5", last[1].NodeID)
		must.Eq(t, Refusal{KindSimulationLimit, reasonUnitLimit}, Refusal{last[1].Kind, last[1].Reason})
	})

	t.Run("nothing is left of the pass", func(t *testing.T) {
		p := planner(1, 0, "n4")
		p.Budget = newBudget(0, 1)
		p.Budget.spend(1)
		plan, skips := mustPlan(t, p, twoCandidates())
		must.Nil(t, plan)
		must.Eq(t, 1, p.Budget.pass)
		for _, s := range skips[len(skips)-2:] {
			must.Eq(t, Refusal{KindSimulationLimit, reasonPassLimit}, Refusal{s.Kind, s.Reason})
		}
	})

	t.Run("no work needs no budget", func(t *testing.T) {
		p := planner(0, 0)
		p.Budget = newBudget(0, 1)
		p.Budget.spend(1)
		_, skips := mustPlan(t, p, twoCandidates())
		must.Len(t, 1, skips)
		must.Eq(t, KindNoBlockedWork, skips[0].Kind)
	})

	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := planner(1, 0, "n4").Plan(ctx, twoCandidates())
		must.ErrorIs(t, err, context.Canceled)
	})

	t.Run("a failed read", func(t *testing.T) {
		broken := errors.New("broken")
		p := (&fakeSimulation{begin: map[string]error{"default/big-0/big@0": broken}}).use(testPlanner(func(c *Config) {
			c.Trigger = TriggerBlocked
		}))
		p.Blocked = works(1)
		_, _, err := p.Plan(context.Background(), twoCandidates())
		must.ErrorIs(t, err, broken)
		must.ErrorContains(t, err, "default/big-0 group big")
	})

	t.Run("the scheduler places nothing for it", func(t *testing.T) {
		for _, none := range []error{scheduler.ErrNoPlacement, scheduler.ErrNotCurrentVersion} {
			p := (&fakeSimulation{begin: map[string]error{"default/big-0/big@0": none}}).use(testPlanner(func(c *Config) {
				c.Trigger = TriggerBlocked
			}))
			p.Blocked = works(1)
			plan, skips := mustPlan(t, p, twoCandidates())
			must.Nil(t, plan)
			must.Eq(t, KindNoBlockedWork, skips[0].Kind)
		}
	})
}

// twoWaitingUnits stores two units with a candidate each, a-1 in dc1 and b-1 in
// dc2, which is worth more to drain.
func twoWaitingUnits(t *testing.T) *ctlHarness {
	t.Helper()
	c := newCtlHarness(t)
	c.cfg.Trigger, c.cfg.MaxConcurrentDrains = TriggerBlocked, 2
	c.fragmentedUnit("default", "dc1", "a", 1000)
	c.fragmentedUnit("default", "dc2", "b", 1200)
	return c
}

func inDatacenters(dcs ...string) func(*structs.Job) {
	return func(j *structs.Job) { j.Datacenters = dcs }
}

// TestReconcile_BlockedWorkOneDrain checks that one work starts one drain,
// although two units could make room for it.
func TestReconcile_BlockedWorkOneDrain(t *testing.T) {
	ci.Parallel(t)

	c := twoWaitingUnits(t)
	c.waits("big", 3500, 500, inDatacenters("dc1", "dc2"))
	c.start()

	st := c.pass()

	starts := c.applier.CallsOf("StartDrain")
	must.Len(t, 1, starts)
	must.Eq(t, uid("b-1"), starts[0].NodeID)
	must.Len(t, 1, st.Plans)
	must.Eq(t, "default/big/big@0", st.Plans[0].Work.Key())
	must.Len(t, 1, c.pub.Of(structs.TypeRebalancePlanned))
	var units []Skip
	for _, s := range st.Skips {
		if s.Kind == KindNoBlockedWork {
			units = append(units, s)
		}
	}
	must.Eq(t, []Skip{{
		NodePool: "default", Datacenter: "dc1", Kind: KindNoBlockedWork,
		Reason: "a drain for default/big/big@0 was planned on node b-1",
	}}, units)
}

// TestBlocked_Priority checks what is told about work of a lower priority than the
// allocations of the only candidate, and that nothing else than the trigger
// "blocked" looks at the priority.
func TestBlocked_Priority(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) *ctlHarness {
		c := newCtlHarness(t)
		c.cfg.Trigger = TriggerBlocked
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.updateJob(c.storedJob("job-n"), priority(60))
		return c
	}

	t.Run("the status", func(t *testing.T) {
		c := setup(t)
		c.waits("same", 3500, 500, priority(60), nowhere)
		c.waits("low", 3500, 500)
		c.start()
		st := c.pass()
		must.SliceEmpty(t, st.Plans)
		must.Eq(t, map[string]string{
			"same": "no_fit, , 1 nodes checked, ${meta.rack} = none (1)",
			"low":  "no_fit, , 1 nodes checked, its drain would move work of a higher priority (1)",
		}, workStates(st))
	})

	t.Run("nothing is simulated", func(t *testing.T) {
		c := setup(t)
		c.waits("low", 3500, 500)
		c.start()
		h := c.hookSimulation(nil)
		st := c.pass()
		must.Eq(t, SkipKind("blocked_work_priority"), skipNode(st, "n-1").Kind)
		must.False(t, skipNode(st, "n-1").Simulated)
		must.Zero(t, h.begun.Load())
		must.Zero(t, h.checked.Load(), must.Sprint("no node has the CPU of the work free"))
	})

	t.Run("the other trigger", func(t *testing.T) {
		c := setup(t)
		c.cfg.Trigger = TriggerFragmentation
		c.waits("low", 3500, 500)
		c.start()
		c.pass()
		c.wantStarts("n-1")
	})

	t.Run("a manual move", func(t *testing.T) {
		c := setup(t)
		c.waits("low", 3500, 500)
		c.leader()
		res := c.move("n-1")
		must.True(t, res.Started, must.Sprint(res.Refusal))
	})

	t.Run("a priority that is raised while the pass plans", func(t *testing.T) {
		c := setup(t)
		c.waits("same", 3500, 500, priority(60))
		c.start()
		c.hookSimulation(func(check int32) {
			if check == 1 {
				c.updateJob(c.storedJob("job-n"), priority(61))
			}
		})
		st := c.pass()
		must.Len(t, 1, st.Plans)
		must.SliceEmpty(t, c.applier.Calls())
		must.Eq(t, KindStartChanged, skipNode(st, "n-1").Kind)
	})
}

// TestReconcile_BlockedWorkOrder checks that the drains start in the order of the
// work they are for, and not by what they improve.
func TestReconcile_BlockedWorkOrder(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, first, second string) *ctlHarness {
		c := twoWaitingUnits(t)
		c.waits("low", 3500, 500, inDatacenters(second))
		c.waits("high", 3500, 500, priority(60), inDatacenters(first))
		return c
	}
	for first, want := range map[string][]string{"dc1": {"a-1", "b-1"}, "dc2": {"b-1", "a-1"}} {
		second := map[string]string{"dc1": "dc2", "dc2": "dc1"}[first]
		c := setup(t, first, second)
		c.start()

		st := c.pass()

		var started []string
		for _, call := range c.applier.CallsOf("StartDrain") {
			started = append(started, c.nodeName(call.NodeID))
		}
		must.Eq(t, want, started)
		must.Eq(t, "default/high/high@0", st.Plans[0].Work.Key())
		must.Eq(t, "default/low/low@0", st.Plans[1].Work.Key())
	}
}

// TestReconcile_BlockedTurns checks that candidates that make room for work that
// comes later do not keep the others from their turn: every pass begins with those
// that had no check yet.
func TestReconcile_BlockedTurns(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger, c.cfg.DryRun = TriggerBlocked, true
	c.fragmentedUnit("default", "dc1", "n", 1000)
	small := c.addJob("small")
	for i := 4; i <= 9; i++ {
		name := fmt.Sprintf("n-%d", i)
		c.addNode(name, "default", "dc1")
		c.addAlloc("a-"+name, name, small, allocRes(int64(1000+10*i), 500))
	}
	c.waits("first", 3500, 500, priority(90), onNode("n-9"))
	c.waits("second", 3500, 500)
	c.start()

	// The checks of the two works on nine nodes, the plan of n-1 (two checks of
	// a work, the drain, one of the work after it), and two more candidates.
	c.r.unitChecks = 2*(beginChecks+9) + 2*(beginChecks+1) + 2*beginChecks + 8 + (beginChecks + 1) + beginChecks + 2
	for i, want := range []struct {
		plan  string
		waits int // the candidates the limit skipped
	}{
		{"second on n-1", 4}, {"second on n-6", 4}, {"first on n-9", 0}, {"first on n-9", 0},
	} {
		st := c.pass()

		at := must.Sprintf("pass %d, skips: %+v", i+1, st.Skips)
		must.Len(t, 1, st.Plans, at)
		must.Eq(t, want.plan, st.Plans[0].Work.JobID+" on "+st.Plans[0].NodeName, at)
		waits := 0
		for _, s := range st.Skips {
			if s.Kind == KindSimulationLimit {
				waits++
			}
			must.NotEq(t, KindBlockedWorkNoFit, s.Kind, must.Sprint("a node that has room for the second work is not refused"))
		}
		must.Eq(t, want.waits, waits, at)
	}
}

// TestRebalancer_ReloadTrigger checks a reload from one trigger to the other.
func TestRebalancer_ReloadTrigger(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.DryRun = true
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()

	st := c.pass()
	must.Len(t, 1, st.Plans)
	must.Nil(t, st.Plans[0].Work)

	cfg := c.cfg.Copy()
	cfg.Trigger = TriggerBlocked
	c.r.SetConfig(cfg)
	st = c.pass()
	must.SliceEmpty(t, st.Plans)
	must.Eq(t, KindNoBlockedWork, st.Skips[len(st.Skips)-1].Kind)
	c.waits("big", 3500, 500)
	st = c.pass()
	must.Len(t, 1, st.Plans)
	must.Eq(t, "default/big/big@0", st.Plans[0].Work.Key())

	cfg = cfg.Copy()
	cfg.Trigger = TriggerFragmentation
	c.r.SetConfig(cfg)
	st = c.pass()
	must.Len(t, 1, st.Plans)
	must.Nil(t, st.Plans[0].Work)
}

// blockedOnTheCandidate runs the scheduler over the job "app": its group web runs
// on n-1, and its group big waits for room, which only n-1 without web has. The
// rebalancer starts the drain of n-1.
func blockedOnTheCandidate(t *testing.T) (c *ctlHarness, job *structs.Job, started time.Time) {
	t.Helper()
	c = newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	c.addNodes("n", "default", "dc1", 3)
	job = c.addJob("app", func(j *structs.Job) {
		j.Update = structs.UpdateStrategy{}
		web := j.TaskGroups[0]
		web.Update, web.Count = nil, 1
		big := web.Copy()
		big.Name = "big"
		big.Tasks[0].Resources.CPU = 3500
		j.TaskGroups = append(j.TaskGroups, big)
	})
	other := c.addJob("other")
	c.addAlloc("n-a1", "n-1", job, allocRes(1000, 500))
	c.addAlloc("n-a2", "n-2", other, allocRes(1700, 3400))
	c.addAlloc("n-a3", "n-3", other, allocRes(1700, 3400))
	c.schedule(job, structs.EvalTriggerJobRegister)
	must.Eq(t, []string{"big"}, c.blockedGroups(job, viewNow))

	c.advance(time.Hour)
	c.start()
	st := c.pass()
	starts := c.applier.CallsOf("StartDrain")
	must.Len(t, 1, starts, must.Sprintf("skips: %+v", st.Skips))
	must.Eq(t, uid("n-1"), starts[0].NodeID)
	must.Eq(t, "default/app/big@0", st.Plans[0].Work.Key())
	started = c.clock.Now()
	c.advance(time.Minute)
	return c, job, started
}

// TestReconcile_BlockedJobOnTheCandidate runs a drain with the scheduler for the
// group big of a job whose group web runs on the drained node. Every evaluation
// of the job blocks big anew, also the one that moves web.
func TestReconcile_BlockedJobOnTheCandidate(t *testing.T) {
	ci.Parallel(t)

	t.Run("the work gets its room", func(t *testing.T) {
		c, job, started := blockedOnTheCandidate(t)
		c.migrate(job, "n-a1")
		must.Eq(t, []string{"big"}, c.blockedGroups(job, started))
		c.advance(time.Minute)

		st := c.pass()

		must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
		must.Len(t, 1, st.Drains)

		// The client stops web, then the drain completes.
		web, err := c.store.AllocByID(nil, uid("n-a1"))
		must.NoError(t, err)
		web = web.Copy()
		web.ClientStatus = structs.AllocClientStatusComplete
		must.NoError(t, c.store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.next(), []*structs.Allocation{web}))
		c.completeDrain("n-1")
		c.advance(time.Minute)
		c.pass()
		must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
		c.schedule(job, structs.EvalTriggerQueuedAllocs)
		allocs, err := c.store.AllocsByNode(nil, uid("n-1"))
		must.NoError(t, err)
		var live []string
		for _, a := range allocs {
			if !a.TerminalStatus() {
				live = append(live, a.TaskGroup)
			}
		}
		must.Eq(t, []string{"big"}, live)
	})

	t.Run("the drain is canceled when web finds no room", func(t *testing.T) {
		c, job, started := blockedOnTheCandidate(t)
		filler := c.addJob("filler")
		c.addAlloc("f-2", "n-2", filler, allocRes(2100, 100))
		c.addAlloc("f-3", "n-3", filler, allocRes(2100, 100))
		c.migrate(job, "n-a1")
		must.Eq(t, []string{"big", "web"}, c.blockedGroups(job, started))
		c.advance(time.Minute)

		c.pass()

		cancels := c.applier.CallsOf("CancelDrain")
		must.Len(t, 1, cancels)
		must.Eq(t, "blocked evaluation of job default/app", cancels[0].Meta[structs.DrainMetaRebalanceCancelReason])
	})
}

// TestMove_IgnoresBlockedWork checks that a manual move does not ask for blocked
// work.
func TestMove_IgnoresBlockedWork(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Trigger = TriggerBlocked
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.leader()

	res := c.move("n-1")

	must.True(t, res.Started, must.Sprint(res.Refusal))
}
