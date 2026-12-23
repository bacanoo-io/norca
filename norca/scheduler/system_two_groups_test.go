// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// twoGroupsCase is an update of a system job with the groups a and b on four nodes of
// 3900 MHz, two in each zone.
type twoGroupsCase struct {
	size     twoGroupsSize
	rule     string // that the new version adds
	countA   int
	partly   bool   // a runs on one zone only
	parallel [2]int // max_parallel of a and of b, 0 for all at once
}

type twoGroupsSize struct {
	name      string
	old, next [2]int // MHz of a and of b
	fits      bool   // one new a beside one new b
}

// An update never leaves fewer allocations of a group than there were: one is stopped only
// when its replacement is in the same plan, whatever the other group has to wait for.
func TestSystemSched_TwoGroups(t *testing.T) {
	ci.Parallel(t)
	sizes := []twoGroupsSize{
		{"together with the older ones", [2]int{400, 400}, [2]int{500, 500}, true},
		{"only new beside new", [2]int{1500, 1500}, [2]int{2500, 1000}, true},
		{"only new beside new, in turn", [2]int{2500, 1000}, [2]int{1000, 2500}, true},
		{"alone", [2]int{1500, 1500}, [2]int{2500, 2500}, false},
		{"a does not fit", [2]int{1500, 1500}, [2]int{9000, 1600}, false},
	}
	cases, updated := 0, 0
	var faults []string
	for _, size := range sizes {
		for _, rule := range []string{"", "colocate with the other", "quota"} {
			for _, countA := range []int{1, 2} {
				if countA == 2 && size.old[0]*2+size.old[1] > 3900 && size.old[0] != 1500 {
					continue
				}
				for _, partly := range []bool{false, true} {
					for _, a := range []int{0, 1, 2, 4} {
						for _, b := range []int{0, 1, 2, 4} {
							c := twoGroupsCase{size, rule, countA, partly, [2]int{a, b}}
							cases++
							synctest.Test(t, func(t *testing.T) {
								done, faultsOfCase := c.run(t)
								if done {
									updated++
								}
								faults = append(faults, faultsOfCase...)
							})
						}
					}
				}
			}
		}
	}
	t.Logf("%d cases, %d updated to the end, %d faults", cases, updated, len(faults))
	for _, fault := range faults[:min(len(faults), 40)] {
		t.Error(fault)
	}
}

// run returns whether all allocations have the new version at the end, and what went wrong.
func (tc twoGroupsCase) run(t *testing.T) (done bool, faults []string) {
	fail := func(format string, args ...any) {
		faults = append(faults, fmt.Sprintf("%+v: %s", tc, fmt.Sprintf(format, args...)))
	}
	c := newSR6Cluster(t, 0)
	c.OptimizePlan(true)
	for i := range 4 {
		c.nodes = append(c.nodes, sr6Node(t, c.Harness, "dc1", "default", []string{"a", "b"}[i%2]))
	}
	job := sr6Job(structs.JobTypeSystem, "a", "b")
	job.TaskGroups[0].Count = tc.countA
	if tc.partly {
		job.TaskGroups[0].Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: "a", Operand: "="}}
	}
	for i, tg := range job.TaskGroups {
		tg.Meta = map[string]string{"group": tg.Name}
		tg.Tasks[0].Resources.CPU = tc.size.old[i]
		if tc.parallel[i] > 0 {
			tg.Update = &structs.UpdateStrategy{MaxParallel: tc.parallel[i], Stagger: 30 * time.Second}
		}
	}
	next := sr6Change(job, func(j *structs.Job) {
		for i, tg := range j.TaskGroups {
			tg.Tasks[0].Resources.CPU = tc.size.next[i]
		}
		if tc.rule == "colocate with the other" {
			j.TaskGroups[0].Colocate = []*structs.AllocAffinity{{Selector: map[string]string{"group": "b"}, Scope: "${meta.zone}", Required: true}}
		}
	})

	// evaluate processes the evaluations as they get due, and lets the clients report
	start := map[string]int{}
	live := func() (all, updated map[string]int) {
		all, updated = map[string]int{}, map[string]int{}
		for _, allocs := range c.live(job) {
			for _, a := range allocs {
				all[a.TaskGroup]++
				if a.Job.Version == next.Version {
					updated[a.TaskGroup]++
				}
			}
		}
		return all, updated
	}
	evaluate := func(job *structs.Job) {
		eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: job.Type, JobID: job.ID,
			TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending, CreateTime: time.Now().UnixNano()}
		for quiet, round := 0, 0; quiet < 3; round++ {
			if round > 60 {
				fail("no end")
				return
			}
			must.NoError(t, c.State.UpsertEvals(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.Evaluation{eval}))
			plans, created := len(c.Plans), len(c.CreateEvals)
			must.NoError(t, sr6Factory(job.Type)(hclog.NewNullLogger(), nil, c.Snapshot(), c.Harness).Process(eval))
			must.NoError(t, c.State.UpsertEvals(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.Evaluation{c.Evals[len(c.Evals)-1].Copy()}))
			quiet++
			for _, plan := range c.Plans[plans:] {
				if len(plan.NodeUpdate)+len(plan.NodeAllocation) > 0 {
					quiet = 0
				}
				tc.checkPlan(plan, fail)
			}
			all, _ := live()
			for _, tg := range job.TaskGroups {
				if all[tg.Name] < start[tg.Name] {
					fail("round %d: %d of %d allocations of %s are live", round, all[tg.Name], start[tg.Name], tg.Name)
				}
			}
			var ended []*structs.Allocation
			for _, a := range allocsOf(t, c, job) {
				if a.ServerTerminalStatus() && !a.ClientTerminalStatus() {
					a = a.Copy()
					a.ClientStatus = structs.AllocClientStatusComplete
					ended = append(ended, a)
				}
			}
			must.NoError(t, c.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.NextIndex(), ended))
			c.report(job, structs.AllocClientStatusRunning)

			// The next round when there is one, else what the end of an allocation wakes up
			eval = eval.Copy()
			eval.ID, eval.TriggeredBy, eval.Status, eval.WaitUntil, eval.Wait = uuid.Generate(), structs.EvalTriggerQueuedAllocs, structs.EvalStatusPending, time.Time{}, 0
			for _, e := range c.CreateEvals[created:] {
				if e.TriggeredBy == structs.EvalTriggerRollingUpdate {
					eval, quiet = e, 0
					time.Sleep(time.Until(evalDue(e)))
				}
			}
		}
	}
	c.register(job)
	evaluate(job)
	start, _ = live()
	if tc.rule == "quota" {
		used := start["a"]*tc.size.old[0] + start["b"]*tc.size.old[1]
		ns := mock.Namespace()
		ns.Name, ns.Quota = structs.DefaultNamespace, "q"
		spec := &structs.QuotaSpec{Name: "q", Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: used}}}}
		must.NoError(t, c.State.UpsertQuotaSpecs(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.QuotaSpec{spec}))
		must.NoError(t, c.State.UpsertNamespaces(c.NextIndex(), []*structs.Namespace{ns}))
	}
	time.Sleep(time.Hour)
	c.register(next)
	evaluate(next)

	_, updated := live()
	done = updated["a"] == start["a"] && updated["b"] == start["b"]
	if tc.size.fits && tc.countA == 1 && tc.rule != "quota" && !done {
		fail("only %v of %v are updated", updated, start)
	}
	return done, faults
}

// checkPlan checks that each allocation that is stopped for an update has its replacement in
// the same plan.
func (tc twoGroupsCase) checkPlan(plan *structs.Plan, fail func(string, ...any)) {
	placed := slices.Concat(mapValues(plan.NodeAllocation)...)
	for _, stop := range slices.Concat(mapValues(plan.NodeUpdate)...) {
		if !slices.ContainsFunc(placed, func(a *structs.Allocation) bool { return a.PreviousAllocation == stop.ID }) {
			fail("%s is stopped without a new one", stop.Name)
		}
	}
}

func mapValues(m map[string][]*structs.Allocation) (out [][]*structs.Allocation) {
	for _, list := range m {
		out = append(out, list)
	}
	return out
}

func allocsOf(t *testing.T, c *sr6Cluster, job *structs.Job) []*structs.Allocation {
	t.Helper()
	allocs, err := c.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	return allocs
}
