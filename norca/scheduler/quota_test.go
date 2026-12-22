// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// quotaHarness creates a harness with nodes and a namespace limited by a
// quota with the given limit.
func quotaHarness(t *testing.T, limit *structs.QuotaLimit) (*Harness, *structs.Namespace) {
	h := NewHarness(t)
	for i := 0; i < 5; i++ {
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), mock.Node()))
	}
	return h, quotaNamespace(t, h, limit)
}

// quotaNamespace stores a namespace limited by a quota with the given limit.
func quotaNamespace(t *testing.T, h *Harness, limit *structs.QuotaLimit) *structs.Namespace {
	t.Helper()
	limit.Region = "global"
	spec := &structs.QuotaSpec{Name: "q-" + uuid.Short(), Limits: []*structs.QuotaLimit{limit}}
	spec.Canonicalize()
	spec.SetHash()
	must.NoError(t, h.State.UpsertQuotaSpecs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.QuotaSpec{spec}))

	ns := mock.Namespace()
	ns.Quota = spec.Name
	must.NoError(t, h.State.UpsertNamespaces(h.NextIndex(), []*structs.Namespace{ns}))
	return ns
}

func quotaRegisterEval(t *testing.T, h *Harness, job *structs.Job) *structs.Evaluation {
	eval := &structs.Evaluation{
		Namespace:   job.Namespace,
		ID:          uuid.Generate(),
		Priority:    job.Priority,
		TriggeredBy: structs.EvalTriggerJobRegister,
		JobID:       job.ID,
		Status:      structs.EvalStatusPending,
	}
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	return eval
}

func plannedAllocs(plan *structs.Plan) []*structs.Allocation {
	var out []*structs.Allocation
	for _, allocs := range plan.NodeAllocation {
		out = append(out, allocs...)
	}
	return out
}

func TestQuotaIterator_PlacesUpToLimit(t *testing.T) {
	ci.Parallel(t)

	// 3 allocations of 500 MHz fit into 1500 MHz
	h, ns := quotaHarness(t, &structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1500}})

	job := mock.Job()
	job.Namespace = ns.Name
	job.TaskGroups[0].Count = 5
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

	eval := quotaRegisterEval(t, h, job)
	must.NoError(t, h.Process(NewServiceScheduler, eval))

	must.Len(t, 1, h.Plans)
	must.Len(t, 3, plannedAllocs(h.Plans[0]))

	// The remaining placements are blocked on the quota
	must.Len(t, 1, h.CreateEvals)
	blocked := h.CreateEvals[0]
	must.Eq(t, structs.EvalStatusBlocked, blocked.Status)
	must.Eq(t, ns.Quota, blocked.QuotaLimitReached)

	must.Len(t, 1, h.Evals)
	metrics := h.Evals[0].FailedTGAllocs[job.TaskGroups[0].Name]
	must.NotNil(t, metrics)
	must.Eq(t, 2, metrics.CoalescedFailures+1)
	must.Eq(t, []string{"cpu exhausted (2000 > 1500)"}, metrics.QuotaExhausted)
}

// Without memory oversubscription the scheduler places an allocation with its
// memory only, and the quota counts it so: the room the iterator asks for in
// the memory_max dimension is the memory of the group, not its memory_max.
func TestQuotaIterator_MemoryMaxWithoutOversubscription(t *testing.T) {
	ci.Parallel(t)

	h, ns := quotaHarness(t, &structs.QuotaLimit{RegionLimit: &structs.Resources{MemoryMaxMB: 1000}})

	job := mock.Job()
	job.Namespace = ns.Name
	job.TaskGroups[0].Count = 3
	job.TaskGroups[0].Tasks[0].Resources.MemoryMB = 256
	job.TaskGroups[0].Tasks[0].Resources.MemoryMaxMB = 600
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

	eval := quotaRegisterEval(t, h, job)
	must.NoError(t, h.Process(NewServiceScheduler, eval))

	// 3 x 256 MiB fit into 1000 MiB; 2 x 600 MiB would not.
	must.Len(t, 1, h.Plans)
	must.Len(t, 3, plannedAllocs(h.Plans[0]))
	must.Len(t, 0, h.CreateEvals)
}

func TestQuotaIterator_AllocationCount(t *testing.T) {
	ci.Parallel(t)

	h, ns := quotaHarness(t, &structs.QuotaLimit{Allocations: pointer.Of(2)})

	job := mock.BatchJob()
	job.Namespace = ns.Name
	job.TaskGroups[0].Count = 4
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

	eval := quotaRegisterEval(t, h, job)
	must.NoError(t, h.Process(NewBatchScheduler, eval))

	must.Len(t, 1, h.Plans)
	must.Len(t, 2, plannedAllocs(h.Plans[0]))
	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, ns.Quota, h.CreateEvals[0].QuotaLimitReached)
}

func TestQuotaIterator_DestructiveUpdateAtLimit(t *testing.T) {
	ci.Parallel(t)

	// The quota is fully used by the existing allocations; replacing them
	// must still be possible since the old ones are stopped in the same plan.
	h, ns := quotaHarness(t, &structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1500}})

	job := mock.Job()
	job.Namespace = ns.Name
	job.TaskGroups[0].Count = 3
	job.TaskGroups[0].Update = nil
	job.Update = structs.UpdateStrategy{}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

	nodes, err := h.State.Nodes(nil)
	must.NoError(t, err)

	// One allocation per node so their reserved ports don't collide
	var allocs []*structs.Allocation
	for i := 0; i < 3; i++ {
		node := nodes.Next().(*structs.Node)
		alloc := mock.Alloc()
		alloc.Namespace = ns.Name
		alloc.Job = job
		alloc.JobID = job.ID
		alloc.NodeID = node.ID
		alloc.Name = structs.AllocName(job.ID, job.TaskGroups[0].Name, uint(i))
		allocs = append(allocs, alloc)
	}
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))

	// Destructive change
	job2 := job.Copy()
	job2.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job2))

	eval := quotaRegisterEval(t, h, job2)
	must.NoError(t, h.Process(NewServiceScheduler, eval))

	must.Len(t, 1, h.Plans)
	must.Len(t, 3, plannedAllocs(h.Plans[0]))
	must.Len(t, 0, h.CreateEvals)
}

func TestQuotaIterator_Cores(t *testing.T) {
	ci.Parallel(t)

	// mock nodes have 1000 MHz per core: two 1-core allocations fit into
	// 2500 MHz, the third does not.
	h, ns := quotaHarness(t, &structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 2500}})
	for i := 0; i < 3; i++ {
		node := mock.Node()
		node.NodeResources.Cpu.TotalCpuCores = 4
		node.NodeResources.Cpu.ReservableCpuCores = []uint16{0, 1, 2, 3}
		node.ComputeClass()
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	}

	job := mock.Job()
	job.Namespace = ns.Name
	job.TaskGroups[0].Count = 3
	job.TaskGroups[0].Tasks[0].Resources.CPU = 0
	job.TaskGroups[0].Tasks[0].Resources.Cores = 1
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

	eval := quotaRegisterEval(t, h, job)
	must.NoError(t, h.Process(NewServiceScheduler, eval))

	must.Len(t, 1, h.Plans)
	must.Len(t, 2, plannedAllocs(h.Plans[0]))
	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, ns.Quota, h.CreateEvals[0].QuotaLimitReached)
}

func TestQuotaIterator_NoQuota(t *testing.T) {
	ci.Parallel(t)

	// Namespaces without a quota are not limited
	h, _ := quotaHarness(t, &structs.QuotaLimit{Allocations: pointer.Of(1)})

	job := mock.Job()
	job.TaskGroups[0].Count = 4
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

	eval := quotaRegisterEval(t, h, job)
	must.NoError(t, h.Process(NewServiceScheduler, eval))

	must.Len(t, 1, h.Plans)
	must.Len(t, 4, plannedAllocs(h.Plans[0]))
	must.Len(t, 0, h.CreateEvals)
}

func TestQuotaIterator_SystemJob(t *testing.T) {
	ci.Parallel(t)

	h, ns := quotaHarness(t, &structs.QuotaLimit{Allocations: pointer.Of(2)})

	job := mock.SystemJob()
	job.Namespace = ns.Name
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

	eval := quotaRegisterEval(t, h, job)
	must.NoError(t, h.Process(NewSystemScheduler, eval))

	must.Len(t, 1, h.Plans)
	must.Len(t, 2, plannedAllocs(h.Plans[0]))
	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, ns.Quota, h.CreateEvals[0].QuotaLimitReached)
}

func quotaUsedNow(t *testing.T, h *Harness, ns *structs.Namespace) structs.QuotaResources {
	t.Helper()
	usage, err := h.State.QuotaUsageByName(nil, ns.Quota)
	must.NoError(t, err)
	return usage.RegionUsage("global").UsageResources()
}

// quotaSmallJob is a service job of 500 MHz and 256 MB for each allocation,
// without ports and constraints.
func quotaSmallJob(ns *structs.Namespace, count int) *structs.Job {
	job := mock.Job()
	job.Namespace = ns.Name
	job.Constraints, job.Update = nil, structs.UpdateStrategy{}
	tg := job.TaskGroups[0]
	tg.Count, tg.Networks, tg.Update, tg.Constraints = count, nil, nil, nil
	tg.Tasks[0].Services = nil
	tg.Tasks[0].Resources = &structs.Resources{CPU: 500, MemoryMB: 256}
	return job
}

func quotaRun(t *testing.T, h *Harness, job *structs.Job) {
	t.Helper()
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	must.NoError(t, h.Process(NewServiceScheduler, quotaRegisterEval(t, h, job)))
}

// TestQuotaIterator_OverflowPassesNothing: a job that was stored without the
// limits of the validation, with values whose sum does not fit an int64, is
// not placed. Without a bound two tasks of 2^62 count 0 for the quota and for
// the node.
func TestQuotaIterator_OverflowPassesNothing(t *testing.T) {
	ci.Parallel(t)

	for _, value := range []int{int(structs.MaxTaskCPU), 1 << 61, 1 << 62, math.MaxInt} {
		for _, tasks := range []int{2, 4, 8} {
			t.Run(fmt.Sprintf("%d tasks of %d", tasks, value), func(t *testing.T) {
				h, ns := quotaHarness(t, &structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1000, MemoryMB: 1000}})
				for _, set := range []func(*structs.Resources){
					func(r *structs.Resources) { r.CPU = value },
					func(r *structs.Resources) { r.MemoryMB = value },
				} {
					job := quotaSmallJob(ns, 5)
					tg := job.TaskGroups[0]
					set(tg.Tasks[0].Resources)
					for i := 1; i < tasks; i++ {
						task := tg.Tasks[0].Copy()
						task.Name = fmt.Sprint("task", i)
						tg.Tasks = append(tg.Tasks, task)
					}
					quotaRun(t, h, job)
					must.Eq(t, structs.QuotaResources{}, quotaUsedNow(t, h, ns))
				}
			})
		}
	}
}

// TestQuotaIterator_OverflowHidesNoUsage: a stored job whose sum is far below
// zero when it wraps (two sidecars of 2^62 MHz beside a main task of 500)
// does not lower the usage of the quota, so a namespace that uses all of its
// quota has no room again.
func TestQuotaIterator_OverflowHidesNoUsage(t *testing.T) {
	ci.Parallel(t)

	h, ns := quotaHarness(t, &structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1000}})
	quotaRun(t, h, quotaSmallJob(ns, 2)) // 2 * 500
	must.Eq(t, 1000, quotaUsedNow(t, h, ns).CPU)

	job := quotaSmallJob(ns, 1)
	tg := job.TaskGroups[0]
	for _, name := range []string{"one", "two"} {
		side := tg.Tasks[0].Copy()
		side.Name, side.Resources.CPU = name, 1<<62
		side.Lifecycle = &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart, Sidecar: true}
		tg.Tasks = append(tg.Tasks, side)
	}
	quotaRun(t, h, job)
	quotaRun(t, h, quotaSmallJob(ns, 4))
	used := quotaUsedNow(t, h, ns)
	must.Eq(t, 2, used.Allocations)
	must.Eq(t, 1000, used.CPU)
}
