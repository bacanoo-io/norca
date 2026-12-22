// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// TestPlacementFailures asserts on which nodes a placement is tried after one
// of its group found no node.
func TestPlacementFailures(t *testing.T) {
	ci.Parallel(t)

	const hintDC2, hintDC3 = "migrate hint: datacenter dc2", "migrate hint: datacenter dc3"
	job := mock.Job()
	tg := job.TaskGroups[0]
	add := allocPlaceResult{taskGroup: tg}
	update := func(node, status string) allocDestructiveResult {
		alloc := mock.Alloc()
		alloc.NodeID, alloc.ClientStatus = node, status
		return allocDestructiveResult{placeTaskGroup: tg, stopAlloc: alloc}
	}
	running := update("n1", structs.AllocClientStatusRunning)
	kind := func(hint string) placementKind {
		return placementKind{group: tg.Name, version: job.Version, hint: hint}
	}

	// all, none or some nodes
	expect := func(t *testing.T, f *placementFailures, hint string, soft bool, p placementResult, more bool, want ...string) {
		t.Helper()
		nodes, try := f.nodesToTry(kind(hint), soft, p, more)
		switch {
		case len(want) == 0:
			must.False(t, try)
		case want[0] == "all":
			must.True(t, try)
			must.Nil(t, nodes)
		default:
			must.True(t, try)
			must.Eq(t, want, nodes)
		}
	}

	t.Run("room", func(t *testing.T) {
		f := &placementFailures{}
		expect(t, f, "", false, add, false, "all")

		f.addFailed(kind(""), add, true, true)
		expect(t, f, "", false, add, false)
		expect(t, f, "", false, running, false, "n1")
		expect(t, f, "", false, update("n1", structs.AllocClientStatusFailed), false)

		// A placement in free room makes none, one that replaces a
		// running allocation or preempts one does.
		f.addPlaced(&structs.Allocation{NodeID: "n5"}, add)
		expect(t, f, "", false, add, false)
		f.addPlaced(&structs.Allocation{NodeID: "n5"}, update("n2", structs.AllocClientStatusRunning))
		f.addPlaced(&structs.Allocation{NodeID: "n3", PreemptedAllocations: []string{"x"}}, add)
		expect(t, f, "", false, add, false, "n2", "n3")
		expect(t, f, "", false, running, false, "n1", "n2", "n3")

		f.addFailed(kind(""), add, false, true)
		expect(t, f, "", false, add, false)
	})

	t.Run("migrate hint", func(t *testing.T) {
		f := &placementFailures{}
		f.addFailed(kind(hintDC2), add, true, true)
		expect(t, f, hintDC2, false, add, false)
		expect(t, f, hintDC2, true, add, false, "all")
		expect(t, f, hintDC3, false, add, false, "all")
		expect(t, f, "", false, add, false, "all")

		f.addFailed(kind(""), add, true, true)
		expect(t, f, hintDC2, true, add, false)
		expect(t, f, hintDC3, false, add, false)
	})

	t.Run("rules beyond the node", func(t *testing.T) {
		f := &placementFailures{}
		f.addFailed(kind(""), add, true, true)
		expect(t, f, "", false, add, true)
		expect(t, f, "", false, running, true, "all")
		f.addPlaced(&structs.Allocation{NodeID: "n5"}, add)
		expect(t, f, "", false, add, true, "all")

		// but not without a limit
		for range maxFullRetries {
			f.addFailed(kind(""), running, true, true)
		}
		expect(t, f, "", false, add, true)
		expect(t, f, "", false, running, true, "n1")

		// nor when every node lacked room only
		f = &placementFailures{}
		f.addFailed(kind(""), add, true, false)
		expect(t, f, "", false, running, true, "n1")
		expect(t, f, "", false, add, true)
	})

	t.Run("a volume for each", func(t *testing.T) {
		first, second := kind(""), kind("")
		first.name, second.name = "web[0]", "web[1]"
		f := &placementFailures{}
		f.addFailed(first, add, true, true)
		_, try := f.nodesToTry(first, false, add, false)
		must.False(t, try)
		_, try = f.nodesToTry(second, false, add, false)
		must.True(t, try)

		// When every node lacked room only, there is none for the others
		f.addFailed(second, add, true, false)
		third := kind("")
		third.name = "web[2]"
		_, try = f.nodesToTry(third, false, add, false)
		must.False(t, try)
	})

	t.Run("versions", func(t *testing.T) {
		f := &placementFailures{}
		f.addFailed(kind(""), add, true, true)
		next := kind("")
		next.version++
		_, try := f.nodesToTry(next, false, add, false)
		must.True(t, try)
	})
}

// TestServiceSched_UpdateAfterFailedUpdate asserts that an update that finds no
// room does not hold up the ones after it: those that fit into the room of the
// allocation they replace, and a new allocation that fits into the room one of
// them left.
func TestServiceSched_UpdateAfterFailedUpdate(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	job := mock.Job()
	job.Update = structs.UpdateStrategy{}
	tg := job.TaskGroups[0]
	tg.Count, tg.Update, tg.Networks, tg.Constraints = 4, nil, nil, nil
	tg.EphemeralDisk.SizeMB = 10
	task := tg.Tasks[0]
	task.Resources.CPU, task.Resources.MemoryMB, task.Resources.Networks = 100, 500, nil

	// The nodes of the first two allocations are too small for the update.
	memory := []int64{700, 700, 1100, 1100}
	var allocs []*structs.Allocation
	for i, mb := range memory {
		node := mock.Node()
		node.NodeResources.Memory.MemoryMB = mb
		node.ReservedResources, node.Reserved = nil, nil
		must.NoError(t, node.ComputeClass())
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))

		alloc := mock.AllocForNode(node)
		alloc.Job, alloc.JobID = job, job.ID
		alloc.Name = structs.AllocName(job.ID, tg.Name, uint(i))
		alloc.ClientStatus = structs.AllocClientStatusRunning
		alloc.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{
			task.Name: {
				Cpu:    structs.AllocatedCpuResources{CpuShares: 100},
				Memory: structs.AllocatedMemoryResources{MemoryMB: 500},
			},
		}}
		allocs = append(allocs, alloc)
	}
	next := job.Copy()
	next.TaskGroups[0].Tasks[0].Resources.MemoryMB = 1000
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))

	eval := &structs.Evaluation{
		Namespace: job.Namespace, ID: uuid.Generate(), JobID: job.ID, Priority: job.Priority,
		TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending, Type: job.Type,
	}
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(t, h.Process(NewServiceScheduler, eval))

	must.Len(t, 1, h.Plans, must.Sprintf("%+v", h.Evals[0].FailedTGAllocs[tg.Name]))
	placed := make(map[string]string)
	for node, list := range h.Plans[0].NodeAllocation {
		for _, alloc := range list {
			placed[alloc.Name] = node
		}
	}
	must.Eq(t, map[string]string{
		allocs[2].Name: allocs[2].NodeID,
		allocs[3].Name: allocs[3].NodeID,
	}, placed)
	must.Len(t, 0, h.Plans[0].NodeUpdate[allocs[0].NodeID])
	must.Len(t, 1, h.Plans[0].NodeUpdate[allocs[2].NodeID])

	// Both that failed are counted.
	metric := h.Evals[0].FailedTGAllocs[tg.Name]
	must.NotNil(t, metric)
	must.Eq(t, 1, metric.CoalescedFailures)
	must.Eq(t, 2, h.Evals[0].QueuedAllocations[tg.Name])
}

// The quota has 1599 MB, and two groups use 500 and 600 of them. In the new
// version the first group has 2 allocations of 1000 MB and the second one 50 MB.
// The first update exceeds the quota. The second one leaves room in it, so the
// new allocation of the first group is placed, on the node that is empty.
func TestServiceSched_PlacementAfterQuotaFailure(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	for range 3 {
		node := mock.Node()
		node.NodeResources.Memory.MemoryMB = int64(node.ReservedResources.Memory.MemoryMB) + 1040
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	}
	ns := quotaNamespace(t, h, &structs.QuotaLimit{RegionLimit: &structs.Resources{MemoryMB: 1599}})
	job := quotaSmallJob(ns, 1)
	big := job.TaskGroups[0]
	big.Name = "big"
	big.Tasks[0].Resources.MemoryMB = 500
	small := big.Copy()
	small.Name = "small"
	small.Tasks[0].Resources.MemoryMB = 600
	job.TaskGroups = append(job.TaskGroups, small)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	must.NoError(t, h.Process(NewServiceScheduler, quotaRegisterEval(t, h, job)))
	must.Len(t, 2, plannedAllocs(h.Plans[0]))

	next := job.Copy()
	next.TaskGroups[0].Count = 2
	next.TaskGroups[0].Tasks[0].Resources.MemoryMB = 1000
	next.TaskGroups[1].Tasks[0].Resources.MemoryMB = 50
	for _, a := range plannedAllocs(h.Plans[0]) {
		if a.TaskGroup == "small" { // it stays where it is
			next.TaskGroups[1].Constraints = []*structs.Constraint{{LTarget: "${node.unique.id}", RTarget: a.NodeID, Operand: "="}}
		}
	}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	must.NoError(t, h.Process(NewServiceScheduler, quotaRegisterEval(t, h, next)))
	var placed []string
	for _, a := range plannedAllocs(h.Plans[1]) {
		placed = append(placed, a.Name)
	}
	must.SliceContainsAll(t, placed, []string{structs.AllocName(job.ID, "big", 1), structs.AllocName(job.ID, "small", 0)})
}

// An allocation failed and waits 30 seconds for its rescheduling. The plan notes the
// evaluation for it, but the allocation does not run: its node is free for another one
// of a group with distinct_hosts.
func TestServiceSched_FailedAllocationLeavesItsHost(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(2)
	job.Constraints = append(job.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts})
	h, nodes, job := rvHarness(t, 1, job)
	rvUpsert(t, h, rvAlloc(job, 0, rvFailedAt(time.Now()), func(a *structs.Allocation) { a.NodeID = nodes[0].ID }))

	replProcess(t, h, job, structs.EvalTriggerScaling)
	must.Eq(t, map[uint64][]int{job.Version: {1}}, rvLive(t, h, job))
}

// updateCase is a cluster with one allocation of a job on each node, and a new version
// of the job, whose allocations need 1000 MB.
func updateCase(t *testing.T, memory []int64, maxParallel int, constraints ...*structs.Constraint) (*Harness, *structs.Job) {
	t.Helper()
	job := rvJob(len(memory), rvUpdate(maxParallel, 0))
	tg := job.TaskGroups[0]
	tg.Networks, tg.EphemeralDisk.SizeMB = nil, 10
	tg.Tasks[0].Resources.CPU, tg.Tasks[0].Resources.MemoryMB, tg.Tasks[0].Resources.Networks = 100, 500, nil
	h := NewHarness(t)
	h.OptimizePlan(true)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	for i, mb := range memory {
		node := mock.Node()
		node.Meta["rack"] = fmt.Sprint(i)
		node.NodeResources.Memory.MemoryMB = mb
		node.ReservedResources, node.Reserved = nil, nil
		must.NoError(t, node.ComputeClass())
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
		rvUpsert(t, h, rvAlloc(job, i, func(a *structs.Allocation) {
			a.NodeID = node.ID
			a.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{
				"web": {Cpu: structs.AllocatedCpuResources{CpuShares: 100}, Memory: structs.AllocatedMemoryResources{MemoryMB: 500}},
			}}
		}))
	}
	next := job.Copy()
	next.Constraints = append(next.Constraints, constraints...)
	next.TaskGroups[0].Tasks[0].Resources.MemoryMB = 1000
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	return h, stored
}

// The first two of four allocations do not fit in their new version, also not on their
// own nodes. With max_parallel = 1 the third one is updated in their place, and only
// that one: the fourth waits until it is healthy.
func TestServiceSched_UpdateTakesTheNextOne(t *testing.T) {
	ci.Parallel(t)
	h, job := updateCase(t, []int64{700, 700, 1100, 1100}, 1)
	replProcess(t, h, job, structs.EvalTriggerJobRegister)
	must.Eq(t, map[uint64][]int{job.Version - 1: {0, 1, 3}, job.Version: {2}}, rvLive(t, h, job))
	eval := h.Evals[len(h.Evals)-1]
	must.Eq(t, 1, eval.FailedTGAllocs["web"].CoalescedFailures)
	must.NotEq(t, "", eval.BlockedEval)

	// None is updated while the new one has not reported its health
	replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
	must.Eq(t, map[uint64][]int{job.Version - 1: {0, 1, 3}, job.Version: {2}}, rvLive(t, h, job))
}

// None fits: each is tried, and all stay as they are.
func TestServiceSched_UpdateFitsNowhere(t *testing.T) {
	ci.Parallel(t)
	h, job := updateCase(t, []int64{700, 700, 700}, 1)
	replProcess(t, h, job, structs.EvalTriggerJobRegister)
	must.Eq(t, map[uint64][]int{job.Version - 1: {0, 1, 2}}, rvLive(t, h, job))
	eval := h.Evals[len(h.Evals)-1]
	must.Eq(t, 2, eval.FailedTGAllocs["web"].CoalescedFailures)
	must.Eq(t, 1, eval.QueuedAllocations["web"])
}

// Only the last allocation fits in its new version, on a node of its own rack, which no
// other one may use. A few updates of an evaluation are tried on all nodes after the
// first failure. They are not always the same ones, so its turn comes, whatever
// max_parallel and the number of allocations are, and also behind another group.
func TestServiceSched_UpdateGetsItsTurn(t *testing.T) {
	ci.Parallel(t)
	for _, groups := range []int{1, 2} {
		for maxParallel := 1; maxParallel <= 5; maxParallel++ {
			for count := 2; count <= 13; count++ {
				t.Run(fmt.Sprintf("groups %d max_parallel %d count %d", groups, maxParallel, count), func(t *testing.T) {
					h, job := turnCase(t, groups, count, maxParallel)
					for range 60 {
						replProcess(t, h, job, structs.EvalTriggerQueuedAllocs)
						if updated := rvLive(t, h, job)[job.Version]; len(updated) > 0 {
							must.Eq(t, []int{count - 1}, updated)
							return
						}
					}
					t.Fatal("not updated in 60 evaluations")
				})
			}
		}
	}
}

// turnCase is a cluster with a small node for each allocation of a job, each in a rack of
// its own, and a large node in the rack of the last allocation of the last group.
func turnCase(t *testing.T, groups, count, maxParallel int) (*Harness, *structs.Job) {
	t.Helper()
	job := rvJob(count, rvUpdate(maxParallel, 0))
	tg := job.TaskGroups[0]
	tg.Networks, tg.EphemeralDisk.SizeMB = nil, 10
	tg.Tasks[0].Resources.CPU, tg.Tasks[0].Resources.MemoryMB, tg.Tasks[0].Resources.Networks = 100, 500, nil
	if groups == 2 {
		first := tg.Copy()
		first.Name = "first"
		job.TaskGroups = []*structs.TaskGroup{first, tg}
	}
	h := NewHarness(t)
	h.OptimizePlan(true)
	node := func(rack string, mb int64) *structs.Node {
		n := mock.Node()
		n.Meta["rack"], n.NodeResources.Memory.MemoryMB = rack, mb
		n.ReservedResources, n.Reserved = nil, nil
		must.NoError(t, n.ComputeClass())
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		return n
	}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	for _, tg := range job.TaskGroups {
		for i := range count {
			n := node(fmt.Sprintf("%s-%d", tg.Name, i), 700)
			rvUpsert(t, h, rvAlloc(job, i, func(a *structs.Allocation) {
				a.NodeID, a.TaskGroup, a.Name = n.ID, tg.Name, structs.AllocName(job.ID, tg.Name, uint(i))
				a.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{
					"web": {Cpu: structs.AllocatedCpuResources{CpuShares: 100}, Memory: structs.AllocatedMemoryResources{MemoryMB: 500}},
				}}
			}))
		}
	}
	node(fmt.Sprintf("web-%d", count-1), 4000)
	next := job.Copy()
	next.Constraints = append(next.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctProperty, LTarget: "${meta.rack}"})
	for _, tg := range next.TaskGroups {
		tg.Tasks[0].Resources.MemoryMB = 1000
	}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	return h, stored
}
