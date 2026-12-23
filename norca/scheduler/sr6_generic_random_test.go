// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// genericRun is a random run of one service or batch job of several groups. Its events are
// those of systemRun, whose helpers it uses, and changes of the counts.
type genericRun struct {
	*systemRun
	evals, failed, placed int // evaluations, those with a failed placement, those that place
}

func (g *genericRun) event() string {
	if g.r.Intn(4) > 0 {
		return g.clusterEvent(g.r.Intn(len(g.nodes)), g.r.Intn(12), 6)
	}
	next := g.job.Copy()
	tg := next.TaskGroups[g.r.Intn(len(next.TaskGroups))]
	tg.Count = g.r.Intn(7)
	g.logf("job: %s count %d", tg.Name, tg.Count)
	g.register(next)
	g.job = next
	return structs.EvalTriggerScaling
}

// step evaluates the job, first as job plan does, and checks:
//   - the plan of job plan is that of the run, with the same queued and failed counts;
//   - what is asked, placed and failed adds up in each group;
//   - no node has more on it than it can hold;
//   - with what is queued, no group is below its count: nothing is missing unnoticed.
func (g *genericRun) step(trigger string) {
	before := g.allocsByID()
	eval := &structs.Evaluation{
		ID: fmt.Sprintf("00000000-0000-0000-0000-%012d", g.nextIndex), Namespace: g.job.Namespace, Priority: g.job.Priority,
		Type: g.job.Type, JobID: g.job.ID, TriggeredBy: trigger, Status: structs.EvalStatusPending,
	}
	must.NoError(g.t, g.State.UpsertEvals(structs.MsgTypeTestSetup, g.NextIndex(), []*structs.Evaluation{eval}))
	dryPlan, dryEval := g.dryRun(eval)
	dry := g.changesOfPlan(dryPlan, before)

	plans := len(g.Plans)
	must.NoError(g.t, g.Process(sr6Factory(g.job.Type), eval))
	ended := g.Evals[len(g.Evals)-1]
	var plan *structs.Plan
	if len(g.Plans) > plans {
		plan = g.Plans[len(g.Plans)-1]
	}
	if len(g.Plans) > plans+1 {
		g.fail("plans %d for one evaluation", len(g.Plans)-plans)
	}
	did := g.changesOfPlan(plan, before)
	g.logf("  %v queued %v", did, ended.QueuedAllocations)

	g.evals++
	if len(ended.FailedTGAllocs) > 0 {
		g.failed++
	}
	if plan != nil && len(plan.NodeAllocation) > 0 {
		g.placed++
	}

	live := map[string]int{}
	for _, allocs := range g.live(g.job) {
		for _, a := range allocs {
			if a.ClientStatus != structs.AllocClientStatusUnknown { // it has a replacement
				live[a.TaskGroup]++
			}
		}
	}
	for _, tg := range g.job.TaskGroups {
		d, q := did[tg.Name], ended.QueuedAllocations[tg.Name]
		failed := 0
		if metric := ended.FailedTGAllocs[tg.Name]; metric != nil {
			failed = metric.CoalescedFailures + 1
		}
		dryFailed := 0
		if metric := dryEval.FailedTGAllocs[tg.Name]; metric != nil {
			dryFailed = metric.CoalescedFailures + 1
		}
		if d != dry[tg.Name] || q != dryEval.QueuedAllocations[tg.Name] || failed != dryFailed {
			g.fail("plan-differs %s: plan %+v queued %d failed %d, run %+v queued %d failed %d", tg.Name,
				dry[tg.Name], dryEval.QueuedAllocations[tg.Name], dryFailed, d, q, failed)
		}
		asked := 0
		if u := dryPlan.Annotations.DesiredTGUpdates[tg.Name]; u != nil {
			asked = int(u.Place + u.Migrate + u.DestructiveUpdate + u.Canary)
			if stops := int(u.Stop + u.Migrate + u.DestructiveUpdate); stops < dry[tg.Name].stopped {
				g.fail("annotation-stop %s: %+v, the plan stops %d", tg.Name, *u, dry[tg.Name].stopped)
			}
		}
		if d.placed+failed != asked || q != failed {
			g.fail("asked %s: %d asked, %d placed, %d failed, %d queued", tg.Name, asked, d.placed, failed, q)
		}
		if g.job.Type == structs.JobTypeService && live[tg.Name]+q < tg.Count {
			g.fail("missing %s: count %d, %d live, %d queued", tg.Name, tg.Count, live[tg.Name], q)
		}
		if live[tg.Name] > max(tg.Count, countBefore(before, tg.Name)) {
			g.fail("above-count %s: count %d, %d live", tg.Name, tg.Count, live[tg.Name])
		}
	}
	for i := range g.nodes {
		if used := g.used(g.node(i).ID); used > g.room(g.node(i)) {
			g.fail("room n%d %d of %d", i, used, g.room(g.node(i)))
		}
	}
}

func countBefore(allocs map[string]*structs.Allocation, group string) int {
	n := 0
	for _, a := range allocs {
		if a.TaskGroup == group && !a.TerminalStatus() {
			n++
		}
	}
	return n
}

func runGenericRandom(t *testing.T, seed int64) *genericRun {
	s := &systemRun{sr6Cluster: newSR6Cluster(t, 0), r: rand.New(rand.NewSource(seed)), noted: map[string]bool{}}
	must.NoError(t, s.State.UpsertNodePools(structs.MsgTypeTestSetup, s.NextIndex(), []*structs.NodePool{{Name: "gpu"}}))
	for i := range 2 + s.r.Intn(5) {
		s.nodes = append(s.nodes, sr6Node(t, s.Harness, fmt.Sprintf("dc%d", 1+s.r.Intn(2)),
			[]string{"default", "default", "gpu"}[s.r.Intn(3)], fmt.Sprintf("z%d", s.r.Intn(2))))
		s.logf("n%d %s %s %s", i, s.nodes[i].Datacenter, s.nodes[i].NodePool, s.nodes[i].Meta["zone"])
	}
	s.filler = affinityJob("filler", 10)
	s.register(s.filler)
	s.job = sr6Job([]string{structs.JobTypeService, structs.JobTypeBatch}[s.r.Intn(2)], []string{"a", "b", "c"}[:1+s.r.Intn(3)]...)
	s.job.Datacenters = []string{"dc1", "dc2"}
	for _, tg := range s.job.TaskGroups {
		tg.Tasks[0].Resources.CPU = 300 + 100*s.r.Intn(12)
		tg.Count = 1 + s.r.Intn(6)
		tg.ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, DelayFunction: "constant"} // at once
		if s.r.Intn(3) == 0 {
			tg.MaxClientDisconnect = pointer.Of(time.Hour)
		}
	}
	s.logf("%s groups %d", s.job.Type, len(s.job.TaskGroups))
	g := &genericRun{systemRun: s}
	g.register(g.job)
	g.step(structs.EvalTriggerJobRegister)
	for range 25 {
		if len(g.faults) > 0 {
			break
		}
		g.step(g.event())
	}
	return g
}

func TestGenericSched_RandomCounts(t *testing.T) {
	ci.Parallel(t)
	first, runs := int64(0), int64(100)
	if v := os.Getenv("NORCA_SCHED_SEED"); v != "" {
		first, _ = strconv.ParseInt(v, 10, 64)
		runs = 1
	}
	if v := os.Getenv("NORCA_SCHED_RUNS"); v != "" {
		runs, _ = strconv.ParseInt(v, 10, 64)
	}
	kinds := map[string][]int64{}
	evals, failed, placed := 0, 0, 0
	for seed := first; seed < first+runs; seed++ {
		g := runGenericRandom(t, seed)
		evals, failed, placed = evals+g.evals, failed+g.failed, placed+g.placed
		if len(g.faults) == 0 {
			continue
		}
		kind := strings.Fields(g.faults[0])[0]
		if len(kinds[kind]) < 2 {
			t.Errorf("seed %d %s\n%s", seed, kind, strings.Join(g.log, "\n"))
		}
		kinds[kind] = append(kinds[kind], seed)
	}
	t.Logf("%d evaluations: %d place, %d with a failed placement", evals, placed, failed)
	for kind, seeds := range kinds {
		t.Errorf("%s: %d seeds, such as %v", kind, len(seeds), seeds[:min(8, len(seeds))])
	}
}
