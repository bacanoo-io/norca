// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// orderedResults writes down the results of the reconciler in their order.
func orderedResults(r *reconcileResults) []string {
	var out []string
	for _, s := range r.stop {
		out = append(out, fmt.Sprintf("stop %s %s", s.alloc.ID, s.statusDescription))
	}
	for _, d := range r.destructiveUpdate {
		out = append(out, "replace "+d.stopAlloc.ID)
	}
	for _, u := range r.inplaceUpdate {
		out = append(out, "update "+u.ID)
	}
	for _, p := range r.place {
		prev := ""
		if p.previousAlloc != nil {
			prev = p.previousAlloc.ID
		}
		out = append(out, fmt.Sprintf("place %s of %s for %q", p.name, p.taskGroup.Name, prev))
	}
	return out
}

// The same job and allocations always give the same results in the same order:
// the groups as the job has them, the allocations by index. The order decides
// what is placed when the room, a limit or a quota does not do for all.
func TestReconciler_SameStateSameOrder(t *testing.T) {
	ci.Parallel(t)

	job := rvJob(4)
	job.TaskGroups = nil
	groups := []string{"web", "api", "db", "cache"}
	for _, name := range groups {
		tg := rvJob(4).TaskGroups[0]
		tg.Name = name
		job.TaskGroups = append(job.TaskGroups, tg)
	}
	old := job.Copy()
	old.Version--
	old.JobModifyIndex--

	var allocs, lost []*structs.Allocation
	add := func(group string, index int, change ...func(*structs.Allocation)) {
		a := rvAlloc(old, index, change...)
		a.TaskGroup, a.Name = group, structs.AllocName(job.ID, group, uint(index))
		allocs = append(allocs, a)
	}
	// web: two lost, two failed. api: two too many of one index. db: updates.
	// cache: nothing runs yet. Two groups the job does not have any more.
	add("web", 0)
	add("web", 1)
	lost = slices.Clone(allocs)
	add("web", 2, rvFailedAt(time.Now().Add(-time.Hour)))
	add("web", 3, rvFailedAt(time.Now().Add(-time.Hour)))
	for _, index := range []int{0, 1, 2, 2, 2, 2} {
		add("api", index)
	}
	for index := range 4 {
		add("db", index)
	}
	for _, group := range []string{"zoo", "attic"} {
		add(group, 0)
		add(group, 1)
	}

	update := func(existing *structs.Allocation, job *structs.Job, tg *structs.TaskGroup) (bool, bool, *structs.Allocation) {
		if existing.TaskGroup == "db" {
			return existing.Index()%2 == 0, existing.Index()%2 != 0, nil
		}
		return allocUpdateFnInplace(existing, job, tg)
	}
	run := func() *reconcileResults {
		return rvCase{job: job, allocs: allocs, nodes: rvNodes(structs.NodeStatusDown, lost...), updateFn: update}.run(t)
	}

	want := run()
	var placed []string
	for _, p := range want.place {
		placed = append(placed, p.name)
	}
	must.Eq(t, []string{
		"job.web[2]", "job.web[3]", "job.web[0]", "job.web[1]",
		"job.cache[0]", "job.cache[1]", "job.cache[2]", "job.cache[3]",
	}, placed)

	for range 50 {
		rand.Shuffle(len(allocs), func(i, j int) { allocs[i], allocs[j] = allocs[j], allocs[i] })
		must.Eq(t, orderedResults(want), orderedResults(run()))
	}
}

// Allocations of one index have a fixed order too, and surplus ones stop from
// the other end: the highest index first, the newest of an index first.
func TestAllocSet_Order(t *testing.T) {
	ci.Parallel(t)

	job := rvJob(3)
	created := func(index uint64) func(*structs.Allocation) {
		return func(a *structs.Allocation) { a.CreateIndex = index }
	}
	want := []*structs.Allocation{
		rvAlloc(job, 0, created(9)), rvAlloc(job, 2, created(5)), rvAlloc(job, 2, created(7)),
		rvAlloc(job, 2, created(7)), rvAlloc(job, 10, created(1)),
	}
	if want[2].ID > want[3].ID {
		want[2], want[3] = want[3], want[2]
	}
	set := make(allocSet)
	for _, a := range want {
		set[a.ID] = a
	}
	reversed := slices.Clone(want)
	slices.Reverse(reversed)
	for range 20 {
		must.Eq(t, want, set.nameOrder())
		must.Eq(t, reversed, set.stopOrder())
	}
	must.SliceEmpty(t, allocSet{}.nameOrder())
}

// The nodes come as they are given, the ones that are not ready after them by
// ID, and on each node the groups in the order of the job.
func TestDiffSystemAllocs_Order(t *testing.T) {
	ci.Parallel(t)

	job := mock.SystemJob()
	base := job.TaskGroups[0]
	job.TaskGroups = nil
	for _, name := range []string{"web", "api", "db"} {
		tg := base.Copy()
		tg.Name = name
		job.TaskGroups = append(job.TaskGroups, tg)
	}
	var ready []*structs.Node
	var want []string
	for range 5 {
		node := mock.Node()
		ready = append(ready, node)
		for _, tg := range job.TaskGroups {
			want = append(want, node.ID+" "+tg.Name)
		}
	}
	tainted := map[string]*structs.Node{}
	var down []string
	var allocs []*structs.Allocation
	for range 5 {
		node := mock.Node()
		node.Status = structs.NodeStatusDown
		tainted[node.ID] = node
		down = append(down, node.ID)
		alloc := mock.SystemAlloc()
		alloc.Job, alloc.JobID, alloc.NodeID = job, job.ID, node.ID
		alloc.Name = fmt.Sprintf("%s.web[0]", job.Name)
		allocs = append(allocs, alloc)
	}
	slices.Sort(down)

	for range 20 {
		diff := diffSystemAllocs(job, ready, nil, tainted, allocs, nil, true, time.Now())
		var placed, lost []string
		for _, p := range diff.place {
			placed = append(placed, p.Alloc.NodeID+" "+p.TaskGroup.Name)
		}
		for _, l := range diff.lost {
			lost = append(lost, l.Alloc.NodeID)
		}
		must.Eq(t, want, placed)
		must.Eq(t, down, lost)
	}
}

// The limit of a rolling update takes other nodes in another evaluation, but
// the same ones when the same evaluation runs again on the same state. The first
// round after a registration has a fixed order, see TestSystemSched_NodeOrder.
func TestSystemSched_RollingUpdateNodes(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	job := mock.SystemJob()
	job.Update = structs.UpdateStrategy{Stagger: time.Minute, MaxParallel: 3}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	var allocs []*structs.Allocation
	for range 20 {
		node := mock.Node()
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
		alloc := mock.SystemAlloc()
		alloc.Job, alloc.JobID, alloc.NodeID = job, job.ID, node.ID
		alloc.Name = fmt.Sprintf("%s.web[0]", job.Name)
		allocs = append(allocs, alloc)
	}
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
	next := job.Copy()
	next.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))

	updated := func(evalID string) []string {
		h.Plans = nil
		snap, err := h.State.Snapshot()
		must.NoError(t, err)
		planner := &planCatcher{Harness: h}
		must.NoError(t, NewSystemScheduler(testlog.HCLogger(t), nil, snap, planner).Process(&structs.Evaluation{
			ID: evalID, Namespace: job.Namespace, JobID: job.ID, Type: job.Type, Priority: job.Priority,
			TriggeredBy: structs.EvalTriggerRollingUpdate, Status: structs.EvalStatusPending,
		}))
		var nodes []string
		for node := range planner.plan.NodeUpdate {
			nodes = append(nodes, node)
		}
		slices.Sort(nodes)
		return nodes
	}

	seen := map[string]bool{}
	for range 5 {
		id := uuid.Generate()
		want := updated(id)
		must.Len(t, 3, want)
		seen[fmt.Sprint(want)] = true
		for range 5 {
			must.Eq(t, want, updated(id))
		}
	}
	must.Greater(t, 1, len(seen))
}

// planCatcher keeps the plan and takes it whole, without a write.
type planCatcher struct {
	*Harness
	plan *structs.Plan
}

func (p *planCatcher) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, State, error) {
	p.plan = plan
	return &structs.PlanResult{
		NodeUpdate: plan.NodeUpdate, NodeAllocation: plan.NodeAllocation, NodePreemptions: plan.NodePreemptions,
	}, nil, nil
}
