// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math/rand"
	"strings"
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
		must.True(t, f.needsAllNodes(second, false, add, false))
		_, try = f.nodesToTry(second, false, add, false)
		must.True(t, try)

		// but not without a limit
		for i := range maxVolumeRetries {
			other := kind("")
			other.name = fmt.Sprintf("web[%d]", i+10)
			f.addFailed(other, add, true, true)
		}
		_, try = f.nodesToTry(second, false, add, false)
		must.False(t, try)
		nodes, try := f.nodesToTry(second, false, running, false)
		must.True(t, try)
		must.Eq(t, []string{"n1"}, nodes)

		// When every node lacked room only, there is none for the others
		f = &placementFailures{}
		f.addFailed(second, add, true, false)
		third := kind("")
		third.name = "web[2]"
		_, try = f.nodesToTry(third, false, add, false)
		must.False(t, try)

		// One that was tried on its own node only says nothing about the others
		f = &placementFailures{}
		f.addFailed(first, add, true, true)
		f.addFailed(second, running, false, false)
		_, try = f.nodesToTry(third, false, add, false)
		must.True(t, try)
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

// volumeCase is a cluster of nodes with a CSI plugin, and a job whose group has a volume
// for each allocation. The volumes are made by the caller.
func volumeCase(t testing.TB, nodes, count int, kind string) (*Harness, *structs.Job) {
	t.Helper()
	h := NewHarness(t)
	h.OptimizePlan(true)
	for range nodes {
		n := mock.Node()
		n.CSINodePlugins = map[string]*structs.CSIInfo{"plugin": {PluginID: "plugin", Healthy: true, NodeInfo: &structs.CSINodeInfo{MaxVolumes: 1000}}}
		n.HostVolumes = map[string]*structs.ClientHostVolumeConfig{"other": {Name: "other", Path: "/other"}}
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
	}
	job := rvJob(count)
	tg := job.TaskGroups[0]
	tg.Networks, tg.EphemeralDisk.SizeMB = nil, 10
	tg.Tasks[0].Resources.CPU, tg.Tasks[0].Resources.MemoryMB, tg.Tasks[0].Resources.Networks = 10, 10, nil
	tg.Volumes = map[string]*structs.VolumeRequest{"data": {
		Name: "data", Type: kind, Source: "data", PerAlloc: true,
		AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
	}}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	return h, stored
}

func volumeCreate(t testing.TB, h *Harness, plugin string, indexes ...int) {
	t.Helper()
	var volumes []*structs.CSIVolume
	for _, i := range indexes {
		v := structs.NewCSIVolume(fmt.Sprintf("data[%d]", i), h.NextIndex())
		v.PluginID, v.Namespace = plugin, structs.DefaultNamespace
		v.AccessMode, v.AttachmentMode = structs.CSIVolumeAccessModeSingleNodeWriter, structs.CSIVolumeAttachmentModeFilesystem
		volumes = append(volumes, v)
	}
	must.NoError(t, h.State.UpsertCSIVolume(h.NextIndex(), volumes))
}

// Each allocation has a volume of its own, and most of them do not exist. Those with a
// volume are placed at once, and the failure says which volume was missing first.
func TestServiceSched_ManyMissingVolumes(t *testing.T) {
	ci.Parallel(t)
	const count = 200
	t.Run("csi", func(t *testing.T) {
		h, job := volumeCase(t, 3, count, structs.VolumeTypeCSI)
		volumeCreate(t, h, "plugin", 77, 150, 199)
		replProcess(t, h, job, structs.EvalTriggerJobRegister)
		must.Eq(t, map[uint64][]int{job.Version: {77, 150, 199}}, rvLive(t, h, job))
		metric := h.Evals[0].FailedTGAllocs["web"]
		must.Eq(t, map[string]int{"missing CSI Volume data[0]": 3}, metric.ConstraintFiltered)
		must.Eq(t, count-4, metric.CoalescedFailures)
	})
	t.Run("host", func(t *testing.T) {
		h, job := volumeCase(t, 3, count, structs.VolumeTypeHost)
		n := mock.Node()
		n.HostVolumes = map[string]*structs.ClientHostVolumeConfig{}
		for _, i := range []int{77, 150, 199} {
			name := fmt.Sprintf("data[%d]", i)
			n.HostVolumes[name] = &structs.ClientHostVolumeConfig{Name: name, Path: "/data"}
		}
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		replProcess(t, h, job, structs.EvalTriggerJobRegister)
		must.Eq(t, map[uint64][]int{job.Version: {77, 150, 199}}, rvLive(t, h, job))
		metric := h.Evals[0].FailedTGAllocs["web"]
		must.Eq(t, map[string]int{FilterConstraintHostVolumes: 4}, metric.ConstraintFiltered)
		must.Eq(t, count-4, metric.CoalescedFailures)
	})
}

// The canary and the replacement of a lost allocation of the version before each miss a
// volume, and each version can use one class of nodes only. The one that is not tried
// waits for the nodes of its version too.
func TestServiceSched_MissingVolumeOfEachVersion(t *testing.T) {
	ci.Parallel(t)
	h, job := volumeCase(t, 0, 2, structs.VolumeTypeCSI)
	var nodes []*structs.Node
	for _, zone := range []string{"z0", "z1", "z0"} {
		n := mock.Node()
		n.Meta["zone"] = zone
		n.CSINodePlugins = map[string]*structs.CSIInfo{"plugin": {PluginID: "plugin", Healthy: true, NodeInfo: &structs.CSINodeInfo{MaxVolumes: 9}}}
		must.NoError(t, n.ComputeClass())
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		nodes = append(nodes, n)
	}
	var versions []*structs.Job
	for _, zone := range []string{"z0", "z1"} {
		next := job.Copy()
		next.Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: zone, Operand: "="}}
		next.TaskGroups[0].Update = &structs.UpdateStrategy{MaxParallel: 1, Canary: 1, HealthCheck: structs.UpdateStrategyHealthCheck_TaskStates,
			MinHealthyTime: time.Second, HealthyDeadline: 5 * time.Minute, ProgressDeadline: 10 * time.Minute}
		must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
		stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		versions = append(versions, stored)
	}
	kept, lost := rvAlloc(versions[0], 1), rvAlloc(versions[0], 0)
	kept.NodeID, lost.NodeID = nodes[0].ID, nodes[2].ID
	rvUpsert(t, h, kept, lost)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[2].ID, structs.NodeStatusDown, 0, nil))

	replProcess(t, h, versions[1], structs.EvalTriggerNodeUpdate)
	must.Len(t, 1, h.CreateEvals)
	blocked := h.CreateEvals[0]
	must.Eq(t, 1, blocked.FailedTGAllocs["web"].CoalescedFailures)
	for _, n := range nodes[:2] {
		eligible, known := blocked.ClassEligibility[n.ComputedClass]
		must.True(t, eligible || !known, must.Sprintf("the evaluation does not wait for zone %s", n.Meta["zone"]))
	}
}

// The updates of 60 allocations, each beside its volume on a node of its own, fit nowhere.
// Not all of them are tried on all nodes. That says nothing about the new index, whose
// volume is on a node with room.
func TestServiceSched_ManyVolumeUpdatesWithoutRoom(t *testing.T) {
	ci.Parallel(t)
	const updates = 60
	job := rvJob(updates, rvUpdate(200, 0), func(tg *structs.TaskGroup) {
		tg.Networks, tg.EphemeralDisk.SizeMB = nil, 10
		tg.Tasks[0].Resources.CPU, tg.Tasks[0].Resources.MemoryMB, tg.Tasks[0].Resources.Networks = 100, 500, nil
		tg.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeHost, Source: "data", PerAlloc: true}}
	})
	h := NewHarness(t)
	h.OptimizePlan(true)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	node := func(index int, memory int64) *structs.Node {
		n := mock.Node()
		name := fmt.Sprintf("data[%d]", index)
		n.HostVolumes = map[string]*structs.ClientHostVolumeConfig{name: {Name: name, Path: "/data"}}
		n.NodeResources.Memory.MemoryMB = memory
		n.ReservedResources, n.Reserved = nil, nil
		must.NoError(t, n.ComputeClass())
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		return n
	}
	for i := range updates {
		n := node(i, 700)
		rvUpsert(t, h, rvAlloc(job, i, func(a *structs.Allocation) {
			a.NodeID = n.ID
			a.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{
				"web": {Cpu: structs.AllocatedCpuResources{CpuShares: 100}, Memory: structs.AllocatedMemoryResources{MemoryMB: 500}},
			}}
		}))
	}
	node(updates, 4000)

	next := job.Copy()
	next.TaskGroups[0].Tasks[0].Resources.MemoryMB, next.TaskGroups[0].Count = 1000, updates+1
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	next, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	replProcess(t, h, next, structs.EvalTriggerJobRegister)
	must.Eq(t, []int{updates}, rvLive(t, h, job)[next.Version])
}

// withoutVolume returns the indexes of the 200 allocations but for 77, 150 and 199.
func withoutVolume() (out []int) {
	for i := range 200 {
		if i != 77 && i != 150 && i != 199 {
			out = append(out, i)
		}
	}
	return out
}

// The volumes exist, but most of them cannot be used on any node: another job has them,
// they take no work, or no node has a healthy plugin for them. Those that can be placed
// are at once.
func TestServiceSched_ManyUnusableVolumes(t *testing.T) {
	ci.Parallel(t)
	change := func(t *testing.T, h *Harness, change func(*structs.CSIVolume)) {
		for _, i := range withoutVolume() {
			vol, err := h.State.CSIVolumeByID(nil, structs.DefaultNamespace, fmt.Sprintf("data[%d]", i))
			must.NoError(t, err)
			vol = vol.Copy()
			change(vol)
			must.NoError(t, h.State.UpsertCSIVolume(h.NextIndex(), []*structs.CSIVolume{vol}))
		}
	}
	for name, tc := range map[string]struct {
		plugin string
		spoil  func(t *testing.T, h *Harness)
	}{
		"in use": {"plugin", func(t *testing.T, h *Harness) {
			other := mock.Alloc()
			must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{other}))
			for _, i := range withoutVolume() {
				must.NoError(t, h.State.CSIVolumeClaim(h.NextIndex(), structs.DefaultNamespace, fmt.Sprintf("data[%d]", i), &structs.CSIVolumeClaim{
					AllocationID: other.ID, NodeID: other.NodeID, Mode: structs.CSIVolumeClaimWrite,
					AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}))
			}
		}},
		"exhausted": {"plugin", func(t *testing.T, h *Harness) {
			change(t, h, func(v *structs.CSIVolume) { v.ResourceExhausted = time.Now() })
		}},
		"no plugin": {"none", func(*testing.T, *Harness) {}},
		"plugin not healthy": {"sick", func(t *testing.T, h *Harness) {
			n := mock.Node()
			n.CSINodePlugins = map[string]*structs.CSIInfo{"sick": {PluginID: "sick", NodeInfo: &structs.CSINodeInfo{MaxVolumes: 1000}}}
			must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			// The order of the tries is another one each time.
			for range 5 {
				h, job := volumeCase(t, 3, 200, structs.VolumeTypeCSI)
				volumeCreate(t, h, tc.plugin, withoutVolume()...)
				volumeCreate(t, h, "plugin", 77, 150, 199)
				tc.spoil(t, h)
				replProcess(t, h, job, structs.EvalTriggerJobRegister)
				must.Eq(t, map[uint64][]int{job.Version: {77, 150, 199}}, rvLive(t, h, job))
				must.Eq(t, 196, h.Evals[0].FailedTGAllocs["web"].CoalescedFailures)
			}
		})
	}
}

// The volumes exist, but most of them cannot be reached from any node, or only from one
// without room, or from many without room. One evaluation places those that fit.
func TestServiceSched_ManyVolumesOutOfReach(t *testing.T) {
	ci.Parallel(t)
	rack := func(i int) map[string]string { return map[string]string{"rack": fmt.Sprintf("r%d", i)} }
	for name, tc := range map[string]struct {
		full     int // so many nodes without room, each in a rack of its own
		topology func(i int) map[string]string
		failures int
	}{
		"nowhere":           {0, func(int) map[string]string { return map[string]string{"rack": "none"} }, 196},
		"other each":        {0, func(i int) map[string]string { return map[string]string{"rack": fmt.Sprint("none", i)} }, 196},
		"one full node":     {200, rack, 196},
		"many full nodes":   {200, func(int) map[string]string { return map[string]string{"zone": "full"} }, 196},
		"another each full": {200, func(i int) map[string]string { return map[string]string{"zone": "full", "rack": rack(i)["rack"]} }, 196},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			for range 3 { // the order of the tries is another one each time
				h, job := volumeCase(t, 3, 200, structs.VolumeTypeCSI)
				for i := range tc.full {
					n := mock.Node()
					n.NodeResources.Cpu.CpuShares, n.ReservedResources = 1, nil
					topology := &structs.CSITopology{Segments: map[string]string{"zone": "full", "rack": rack(i)["rack"]}}
					n.CSINodePlugins = map[string]*structs.CSIInfo{"plugin": {PluginID: "plugin", Healthy: true,
						NodeInfo: &structs.CSINodeInfo{MaxVolumes: 1000, AccessibleTopology: topology}}}
					must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
				}
				volumeCreate(t, h, "plugin", withoutVolume()...)
				var volumes []*structs.CSIVolume
				for _, i := range withoutVolume() {
					vol, err := h.State.CSIVolumeByID(nil, structs.DefaultNamespace, fmt.Sprintf("data[%d]", i))
					must.NoError(t, err)
					vol = vol.Copy()
					vol.Topologies = []*structs.CSITopology{{Segments: tc.topology(i)}}
					volumes = append(volumes, vol)
				}
				must.NoError(t, h.State.UpsertCSIVolume(h.NextIndex(), volumes))
				volumeCreate(t, h, "plugin", 77, 150, 199)
				replProcess(t, h, job, structs.EvalTriggerJobRegister)
				must.Eq(t, map[uint64][]int{job.Version: {77, 150, 199}}, rvLive(t, h, job))
				must.Eq(t, tc.failures, h.Evals[0].FailedTGAllocs["web"].CoalescedFailures)
			}
		})
	}
}

// The nodes that reach a volume are those that the check of the node lets in.
func TestVolumeNodes_AsTheChecker(t *testing.T) {
	ci.Parallel(t)
	rng := rand.New(rand.NewSource(1))
	topology := func(least int) *structs.CSITopology {
		segments := map[string]string{}
		for _, name := range []string{"zone", "rack", "host"}[:least+rng.Intn(4-least)] {
			segments[name] = fmt.Sprint(rng.Intn(3))
		}
		return &structs.CSITopology{Segments: segments}
	}
	var nodes []*structs.Node
	for range 40 {
		n := mock.Node()
		info := &structs.CSIInfo{PluginID: "p", Healthy: rng.Intn(5) > 0, NodeInfo: &structs.CSINodeInfo{}}
		if rng.Intn(5) > 0 {
			info.NodeInfo.AccessibleTopology = topology(0)
		}
		n.CSINodePlugins = map[string]*structs.CSIInfo{"p": info}
		nodes = append(nodes, n)
	}
	plugin := newVolumeNodes(nodes).csi["p"]
	for range 300 {
		topologies := []*structs.CSITopology{topology(0)}
		for range rng.Intn(3) {
			topologies = append(topologies, topology(1))
		}
		var want []string
		for _, n := range nodes {
			if info := n.CSINodePlugins["p"]; info.Healthy && info.NodeInfo.AccessibleTopology.MatchFound(topologies) {
				want = append(want, n.ID)
			}
		}
		must.Eq(t, want, plugin.within("p", topologies, topologyKey(topologies)))
	}
}

// BenchmarkServiceSched_VolumesNotFound is one evaluation of a job with 1000
// allocations, each with a volume that it cannot use, on 1000 nodes.
func BenchmarkServiceSched_VolumesNotFound(b *testing.B) {
	for _, name := range []string{"csi missing", "host missing", "csi without plugin", "csi full rack each", "csi full zone"} {
		b.Run(name, func(b *testing.B) {
			kind := structs.VolumeTypeCSI
			if name == "host missing" {
				kind = structs.VolumeTypeHost
			}
			h, job := volumeCase(b, 1000, 1000, kind)
			if name == "csi without plugin" {
				all := make([]int, 1000)
				for i := range all {
					all[i] = i
				}
				volumeCreate(b, h, "none", all...)
			}
			if strings.HasPrefix(name, "csi full") {
				volumesOnFullNodes(b, h, 1000, name == "csi full zone")
			}
			for b.Loop() {
				eval := &structs.Evaluation{
					Namespace: job.Namespace, ID: uuid.Generate(), JobID: job.ID, Priority: job.Priority,
					TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending, Type: job.Type,
				}
				must.NoError(b, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
				must.NoError(b, h.Process(NewServiceScheduler, eval))
			}
		})
	}
}

// volumesOnFullNodes gives each of the nodes a rack of its own and no room, and creates as
// many volumes: in the zone of all nodes, or each in a rack.
func volumesOnFullNodes(t testing.TB, h *Harness, count int, zone bool) {
	t.Helper()
	iter, err := h.State.Nodes(nil)
	must.NoError(t, err)
	i := 0
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		n := raw.(*structs.Node).Copy()
		n.NodeResources.Cpu.CpuShares, n.ReservedResources = 1, nil
		n.CSINodePlugins["plugin"].NodeInfo.AccessibleTopology = &structs.CSITopology{Segments: map[string]string{"zone": "z", "rack": fmt.Sprint(i)}}
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		i++
	}
	var volumes []*structs.CSIVolume
	for i := range count {
		v := structs.NewCSIVolume(fmt.Sprintf("data[%d]", i), h.NextIndex())
		v.PluginID, v.Namespace = "plugin", structs.DefaultNamespace
		segments := map[string]string{"rack": fmt.Sprint(i)}
		if zone {
			segments = map[string]string{"zone": "z"}
		}
		v.Topologies = []*structs.CSITopology{{Segments: segments}}
		volumes = append(volumes, v)
	}
	must.NoError(t, h.State.UpsertCSIVolume(h.NextIndex(), volumes))
}
