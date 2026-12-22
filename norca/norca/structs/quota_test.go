// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
)

func testQuotaSpec() *QuotaSpec {
	return &QuotaSpec{
		Name: "team-a",
		Limits: []*QuotaLimit{{
			Region:      "global",
			RegionLimit: &Resources{CPU: 1000, MemoryMB: 1000},
			Allocations: pointer.Of(5),
		}},
	}
}

func TestQuotaSpec_Validate(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		modify func(*QuotaSpec)
		errMsg string
	}{
		{name: "valid", modify: func(*QuotaSpec) {}},
		{name: "bad name", modify: func(q *QuotaSpec) { q.Name = "*" }, errMsg: "invalid name"},
		{name: "bad enforce", modify: func(q *QuotaSpec) { q.Enforce = "never" }, errMsg: "invalid enforce mode"},
		{name: "missing region", modify: func(q *QuotaSpec) { q.Limits[0].Region = "" }, errMsg: "missing region"},
		{
			name: "duplicate region",
			modify: func(q *QuotaSpec) {
				q.Limits = append(q.Limits, &QuotaLimit{Region: "global"})
			},
			errMsg: "duplicate limit",
		},
		{
			name:   "devices not supported",
			modify: func(q *QuotaSpec) { q.Limits[0].RegionLimit.Devices = []*RequestedDevice{{Name: "gpu"}} },
			errMsg: "device resources are not supported",
		},
		{
			name:   "cores limit not supported",
			modify: func(q *QuotaSpec) { q.Limits[0].RegionLimit.Cores = 2 },
			errMsg: "cores is not supported",
		},
		{
			name: "defaults above max",
			modify: func(q *QuotaSpec) {
				q.TaskDefaults = &Resources{CPU: 500}
				q.TaskMax = &Resources{CPU: 100}
			},
			errMsg: "cpu exceeds task_max",
		},
		{
			name:   "negative max",
			modify: func(q *QuotaSpec) { q.TaskMax = &Resources{MemoryMB: -1} },
			errMsg: "must not be negative",
		},
		{
			name: "defaults at the limits of a task",
			modify: func(q *QuotaSpec) {
				q.TaskDefaults = &Resources{CPU: int(MaxTaskCPU), MemoryMB: int(MaxTaskMemoryMB), MemoryMaxMB: int(MaxTaskMemoryMB)}
			},
		},
		{
			name:   "default cpu above the limit of a task",
			modify: func(q *QuotaSpec) { q.TaskDefaults = &Resources{CPU: int(MaxTaskCPU) + 1} },
			errMsg: "task_defaults: maximum cpu value is 67108864 MHz; got 67108865",
		},
		{
			name:   "default memory above the limit of a task",
			modify: func(q *QuotaSpec) { q.TaskDefaults = &Resources{MemoryMB: 1 << 62} },
			errMsg: "task_defaults: maximum memory value is 268435456 MB; got 4611686018427387904",
		},
		{
			name:   "default memory_max above the limit of a task",
			modify: func(q *QuotaSpec) { q.TaskDefaults = &Resources{MemoryMaxMB: math.MaxInt} },
			errMsg: "task_defaults: maximum memory_max value is 268435456 MB; got 9223372036854775807",
		},
		{
			// A limit is compared with a sum, it is not added up.
			name: "the largest region limit and maximum",
			modify: func(q *QuotaSpec) {
				q.Limits[0].RegionLimit = &Resources{CPU: math.MaxInt, MemoryMB: math.MaxInt, MemoryMaxMB: math.MaxInt}
				q.Limits[0].Allocations = pointer.Of(math.MaxInt)
				q.TaskMax = &Resources{CPU: math.MaxInt, Cores: math.MaxInt, MemoryMB: math.MaxInt, MemoryMaxMB: math.MaxInt}
			},
		},
		{
			name: "negative region limit means disallowed",
			modify: func(q *QuotaSpec) {
				q.Limits[0].RegionLimit.CPU = -1
				q.Enforce = QuotaEnforceSubmit
				q.TaskDefaults = &Resources{CPU: 100, MemoryMB: 128, MemoryMaxMB: 256}
				q.TaskMax = &Resources{CPU: 1000, Cores: 2}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := testQuotaSpec()
			tc.modify(spec)
			err := spec.Validate()
			if tc.errMsg == "" {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, tc.errMsg)
			}
		})
	}
}

func TestQuotaSpec_HashAndCopy(t *testing.T) {
	ci.Parallel(t)

	spec := testQuotaSpec()
	spec.Canonicalize()
	must.Eq(t, QuotaEnforceSchedule, spec.Enforce)

	h1 := spec.SetHash()
	limitHash := spec.Limits[0].Hash
	must.Len(t, 32, h1)
	must.Len(t, 32, limitHash)

	// Hashing is stable
	must.Eq(t, h1, spec.Copy().SetHash())

	// A copy is independent of the original
	cp := spec.Copy()
	cp.Limits[0].RegionLimit.CPU = 2000
	*cp.Limits[0].Allocations = 10
	must.Eq(t, 1000, spec.Limits[0].RegionLimit.CPU)
	must.Eq(t, 5, *spec.Limits[0].Allocations)

	// Changing a limit changes both hashes
	h2 := cp.SetHash()
	must.NotEq(t, h1, h2)
	must.NotEq(t, limitHash, cp.Limits[0].Hash)

	// Changing the description changes only the spec hash
	cp2 := spec.Copy()
	cp2.Description = "changed"
	must.NotEq(t, h1, cp2.SetHash())
	must.Eq(t, limitHash, cp2.Limits[0].Hash)
}

func TestQuotaLimit_Checks(t *testing.T) {
	ci.Parallel(t)

	limit := testQuotaSpec().Limits[0]
	used := QuotaResources{CPU: 800, MemoryMB: 500, Allocations: 4}

	// Fits
	must.SliceEmpty(t, limit.CheckAdditional(used, QuotaResources{CPU: 200, MemoryMB: 100, Allocations: 1}))

	// CPU and allocations exceeded
	dims := limit.CheckAdditional(used, QuotaResources{CPU: 300, MemoryMB: 100, Allocations: 2})
	must.Eq(t, []string{"cpu exhausted (1100 > 1000)", "allocations exhausted (6 > 5)"}, dims)

	// Reducing usage of an over-committed quota is allowed
	over := QuotaResources{CPU: 2000, MemoryMB: 500, Allocations: 4}
	must.SliceEmpty(t, limit.CheckAdditional(over, QuotaResources{CPU: -100, MemoryMB: -10, Allocations: -1}))
	// But growing a dimension of it is not
	must.Len(t, 1, limit.CheckAdditional(over, QuotaResources{CPU: 1}))

	// Exhausted means no room left
	must.Eq(t, []string{QuotaDimensionCPU}, limit.ExhaustedDimensions(QuotaResources{CPU: 1000}))
	must.Eq(t, []string{QuotaDimensionCPU, QuotaDimensionAllocations},
		limit.ExceededDimensions(QuotaResources{CPU: 1001, Allocations: 6}))

	// Negative limits disallow any usage
	disallowed := &QuotaLimit{Region: "global", RegionLimit: &Resources{MemoryMB: -1}}
	must.Len(t, 1, disallowed.CheckAdditional(QuotaResources{}, QuotaResources{MemoryMB: 1}))
	must.SliceEmpty(t, disallowed.CheckAdditional(QuotaResources{}, QuotaResources{CPU: 1}))
}

func TestQuotaLimit_Remaining(t *testing.T) {
	ci.Parallel(t)

	limit := testQuotaSpec().Limits[0]
	rem := limit.Remaining(QuotaResources{CPU: 400, MemoryMB: 900, Allocations: 1})
	must.Eq(t, int64(600), *rem.CPU)
	must.Eq(t, int64(100), *rem.MemoryMB)
	must.Nil(t, rem.MemoryMaxMB)
	must.Eq(t, int64(4), *rem.Allocations)

	// Memory is the binding dimension: 100 MB left / 50 MB per alloc
	must.Eq(t, 2, rem.MaxAllocs(QuotaResources{CPU: 100, MemoryMB: 50, Allocations: 1}))
	// Allocation count binds
	must.Eq(t, 4, rem.MaxAllocs(QuotaResources{CPU: 1, MemoryMB: 1, Allocations: 1}))

	var unlimited *QuotaRemaining
	must.Eq(t, -1, unlimited.MaxAllocs(QuotaResources{CPU: 1}))
	must.Eq(t, -1, (&QuotaLimit{}).Remaining(QuotaResources{}).MaxAllocs(QuotaResources{CPU: 1}))
}

func TestAllocQuotaResources(t *testing.T) {
	ci.Parallel(t)

	alloc := &Allocation{
		DesiredStatus: AllocDesiredStatusRun,
		ClientStatus:  AllocClientStatusRunning,
		AllocatedResources: &AllocatedResources{
			Tasks: map[string]*AllocatedTaskResources{
				"main": {
					Cpu:    AllocatedCpuResources{CpuShares: 500},
					Memory: AllocatedMemoryResources{MemoryMB: 256, MemoryMaxMB: 512},
				},
				"sidecar": {
					Cpu:    AllocatedCpuResources{CpuShares: 100},
					Memory: AllocatedMemoryResources{MemoryMB: 64},
				},
				"init": {
					Cpu:    AllocatedCpuResources{CpuShares: 1000},
					Memory: AllocatedMemoryResources{MemoryMB: 128},
				},
			},
			TaskLifecycles: map[string]*TaskLifecycleConfig{
				"sidecar": {Hook: TaskLifecycleHookPrestart, Sidecar: true},
				"init":    {Hook: TaskLifecycleHookPrestart},
			},
		},
	}

	// sidecar + max(init, main) per dimension
	must.Eq(t, QuotaResources{CPU: 1100, MemoryMB: 320, MemoryMaxMB: 576, Allocations: 1},
		AllocQuotaResources(alloc))

	alloc.DesiredStatus = AllocDesiredStatusStop
	must.True(t, AllocQuotaResources(alloc).IsZero())
	must.True(t, AllocQuotaResources(nil).IsZero())
}

func TestTaskGroupQuotaResources(t *testing.T) {
	ci.Parallel(t)

	tg := &TaskGroup{
		Name:  "web",
		Count: 3,
		Tasks: []*Task{
			{Name: "a", Resources: &Resources{CPU: 200, MemoryMB: 100}},
			{Name: "b", Resources: &Resources{Cores: 2, MemoryMB: 100, MemoryMaxMB: 300}},
		},
	}
	must.True(t, TaskGroupUsesCores(tg))
	must.Eq(t, QuotaResources{CPU: 200 + 2*1500, MemoryMB: 200, MemoryMaxMB: 400, Allocations: 1},
		TaskGroupQuotaResources(tg, 1500))

	job := &Job{Type: JobTypeService, TaskGroups: []*TaskGroup{tg}}
	must.Eq(t, QuotaResources{CPU: 600, MemoryMB: 600, MemoryMaxMB: 1200, Allocations: 3}, JobQuotaDemand(job))

	// Without memory oversubscription an allocation is counted with its
	// memory, and so is the estimate.
	must.Eq(t, QuotaResources{CPU: 600, MemoryMB: 600, MemoryMaxMB: 600, Allocations: 3},
		JobQuotaDemand(job).WithMemoryOversubscription(false))
	must.Eq(t, JobQuotaDemand(job), JobQuotaDemand(job).WithMemoryOversubscription(true))

	enabled, disabled := true, false
	must.False(t, MemoryOversubscriptionEnabled(nil, nil))
	must.False(t, MemoryOversubscriptionEnabled(&SchedulerConfiguration{}, nil))
	must.True(t, MemoryOversubscriptionEnabled(&SchedulerConfiguration{MemoryOversubscriptionEnabled: true}, nil))
	must.True(t, MemoryOversubscriptionEnabled(&SchedulerConfiguration{},
		&NodePool{SchedulerConfiguration: &NodePoolSchedulerConfiguration{MemoryOversubscriptionEnabled: &enabled}}))
	must.False(t, MemoryOversubscriptionEnabled(&SchedulerConfiguration{MemoryOversubscriptionEnabled: true},
		&NodePool{SchedulerConfiguration: &NodePoolSchedulerConfiguration{MemoryOversubscriptionEnabled: &disabled}}))

	job.Type = JobTypeSystem
	must.True(t, JobQuotaDemand(job).IsZero())
}

// TestAllocQuotaResources_OutOfRange: the usage of an allocation is within
// the limits of a task also when the stored numbers are not, for each form an
// allocation is stored in, and equals the CPU and memory of the fit.
func TestAllocQuotaResources_OutOfRange(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct{ value, cpu, mem int64 }{
		{0, 0, 0}, {500, 500, 500}, {MaxTaskCPU, MaxTaskCPU, MaxTaskCPU}, {MaxTaskCPU + 1, MaxTaskCPU, MaxTaskCPU + 1},
		{MaxTaskMemoryMB, MaxTaskCPU, MaxTaskMemoryMB}, {MaxTaskMemoryMB + 1, MaxTaskCPU, MaxTaskMemoryMB},
		{1 << 62, MaxTaskCPU, MaxTaskMemoryMB}, {math.MaxInt64, MaxTaskCPU, MaxTaskMemoryMB}, {-1, 0, 0}, {math.MinInt64, 0, 0},
	} {
		t.Run(fmt.Sprint(tc.value), func(t *testing.T) {
			task := func() *AllocatedTaskResources {
				return &AllocatedTaskResources{Cpu: AllocatedCpuResources{CpuShares: tc.value},
					Memory: AllocatedMemoryResources{MemoryMB: tc.value, MemoryMaxMB: tc.value}}
			}
			old := &Resources{CPU: int(tc.value), MemoryMB: int(tc.value), MemoryMaxMB: int(tc.value)}
			sidecar := &TaskLifecycleConfig{Hook: TaskLifecycleHookPrestart, Sidecar: true}
			for name, alloc := range map[string]*Allocation{
				"tasks": {AllocatedResources: &AllocatedResources{Tasks: map[string]*AllocatedTaskResources{
					"a": task(), "b": task()}}},
				"sidecar": {AllocatedResources: &AllocatedResources{Tasks: map[string]*AllocatedTaskResources{
					"a": task(), "b": task()}, TaskLifecycles: map[string]*TaskLifecycleConfig{"b": sidecar}}},
				"task resources": {TaskResources: map[string]*Resources{"a": old, "b": old}},
			} {
				used := AllocQuotaResources(alloc)
				must.Eq(t, QuotaResources{CPU: 2 * tc.cpu, MemoryMB: 2 * tc.mem, MemoryMaxMB: 2 * tc.mem, Allocations: 1},
					used, must.Sprint(name))
				fit := alloc.ComparableResources().Flattened
				must.Eq(t, used.CPU, fit.Cpu.CpuShares, must.Sprint(name))
				must.Eq(t, used.MemoryMB, fit.Memory.MemoryMB, must.Sprint(name))
			}
			must.Eq(t, QuotaResources{CPU: tc.cpu, MemoryMB: tc.mem, MemoryMaxMB: tc.mem, Allocations: 1},
				AllocQuotaResources(&Allocation{Resources: old}))

			tg := &TaskGroup{Count: 1, Tasks: []*Task{{Name: "a", Resources: old}, {Name: "b", Resources: old}}}
			must.Eq(t, QuotaResources{CPU: 2 * tc.cpu, MemoryMB: 2 * tc.mem, MemoryMaxMB: 2 * tc.mem, Allocations: 1},
				TaskGroupQuotaResources(tg, 0))
		})
	}

	// Cores are counted with the MHz of a core of the node.
	for _, tc := range []struct {
		cores           int
		perCore, expect int64
	}{
		{2, 1500, 3000}, {math.MaxInt, 1000, MaxTaskCores * 1000}, {math.MaxInt, 4000, MaxTaskCPU}, {4, 1 << 62, MaxTaskCPU},
		{math.MaxInt, math.MaxInt64, MaxTaskCPU}, {-1, 1500, 0}, {2, -1500, 0},
	} {
		tg := &TaskGroup{Count: 1, Tasks: []*Task{{Name: "a", Resources: &Resources{Cores: tc.cores}}}}
		must.Eq(t, tc.expect, TaskGroupQuotaResources(tg, tc.perCore).CPU, must.Sprintf("%d x %d", tc.cores, tc.perCore))
	}
}

// TestQuota_SumOverflow: the demand of a job that adds up to more than an
// int64 holds is refused by a quota of any size, whatever the tasks, the
// groups and the counts.
func TestQuota_SumOverflow(t *testing.T) {
	ci.Parallel(t)

	limits := map[string]*Resources{
		"cpu": {CPU: 1000}, "memory": {MemoryMB: 1000}, "memory_max": {MemoryMaxMB: 1000}}
	for _, value := range []int64{MaxTaskCPU, 1 << 32, 1 << 60, 1 << 61, 1 << 62, math.MaxInt64} {
		for _, tasks := range []int{1, 2, 4, 8} {
			for _, groups := range []int{1, 2, 4} {
				for _, count := range []int{1, 2, 5, 8, int(MaxTaskGroupCount), 1 << 40, math.MaxInt} {
					job := &Job{Type: JobTypeService}
					for range groups {
						tg := &TaskGroup{Count: count}
						for i := range tasks {
							tg.Tasks = append(tg.Tasks, &Task{Name: fmt.Sprint("t", i),
								Resources: &Resources{CPU: int(value), MemoryMB: int(value), MemoryMaxMB: int(value)}})
						}
						job.TaskGroups = append(job.TaskGroups, tg)
					}
					for name, r := range limits {
						for _, used := range []int64{0, 500, 2000} {
							limit := &QuotaLimit{Region: "global", RegionLimit: r}
							must.Len(t, 1, limit.CheckAdditional(QuotaResources{CPU: used, MemoryMB: used, MemoryMaxMB: used},
								JobQuotaDemand(job)), must.Sprintf("%d groups of %d x %d tasks with %s %d pass a quota of 1000: %+v",
								groups, count, tasks, name, value, JobQuotaDemand(job)))
						}
					}
				}
			}
		}
	}

	// A count alone.
	job := &Job{Type: JobTypeService}
	for range 4 {
		job.TaskGroups = append(job.TaskGroups, &TaskGroup{Count: 1 << 62, Tasks: []*Task{{Name: "a", Resources: &Resources{CPU: 1}}}})
	}
	limit := &QuotaLimit{Region: "global", Allocations: pointer.Of(10)}
	must.Len(t, 1, limit.CheckAdditional(QuotaResources{}, JobQuotaDemand(job)))

	// A group with a count below zero does not make room for another group.
	job.TaskGroups = []*TaskGroup{
		{Count: -1000, Tasks: []*Task{{Name: "a", Resources: &Resources{CPU: 100}}}},
		{Count: 20, Tasks: []*Task{{Name: "a", Resources: &Resources{CPU: 100}}}},
	}
	must.Eq(t, 20, JobQuotaDemand(job).Allocations)
	must.Eq(t, 2000, JobQuotaDemand(job).CPU)
}

func TestQuotaPlanDelta(t *testing.T) {
	ci.Parallel(t)

	newAlloc := func(id, ns string, cpu int64) *Allocation {
		return &Allocation{
			ID:            id,
			Namespace:     ns,
			DesiredStatus: AllocDesiredStatusRun,
			ClientStatus:  AllocClientStatusPending,
			AllocatedResources: &AllocatedResources{
				Tasks: map[string]*AllocatedTaskResources{
					"web": {Cpu: AllocatedCpuResources{CpuShares: cpu}, Memory: AllocatedMemoryResources{MemoryMB: 10}},
				},
			},
		}
	}

	existing := map[string]*Allocation{
		"stop":     newAlloc("stop", "a", 100),
		"inplace":  newAlloc("inplace", "a", 100),
		"preempt":  newAlloc("preempt", "b", 100),
		"terminal": newAlloc("terminal", "a", 100),
	}
	existing["terminal"].ClientStatus = AllocClientStatusFailed

	stopped := func(a *Allocation) *Allocation {
		c := a.Copy()
		c.DesiredStatus = AllocDesiredStatusStop
		return c
	}

	plan := &Plan{
		Job: &Job{Namespace: "a"},
		NodeUpdate: map[string][]*Allocation{
			"n1": {stopped(existing["stop"]), stopped(existing["terminal"])},
		},
		NodePreemptions: map[string][]*Allocation{
			"n1": {stopped(existing["preempt"])},
		},
		NodeAllocation: map[string][]*Allocation{
			"n1": {newAlloc("new1", "a", 300), newAlloc("inplace", "a", 150)},
		},
	}

	var lookups int
	delta, err := QuotaPlanDelta(plan,
		func(ns string) (bool, error) { return ns == "a", nil },
		func(id string) (QuotaResources, error) {
			lookups++
			return AllocQuotaResources(existing[id]), nil
		})
	must.NoError(t, err)

	// -100 (stop) + 300 (new) + 50 (in-place growth); preemption in another
	// namespace and the already terminal alloc don't count.
	must.Eq(t, QuotaResources{CPU: 250}, delta)
	must.Eq(t, 4, lookups)
}

func TestQuotaUsage_Entries(t *testing.T) {
	ci.Parallel(t)

	spec := testQuotaSpec()
	spec.Limits = append(spec.Limits, &QuotaLimit{Region: "other", RegionLimit: &Resources{CPU: 1}})
	spec.SetHash()

	usage := NewQuotaUsage(spec, "global")
	must.MapLen(t, 1, usage.Used)
	entry := usage.RegionUsage("global")
	must.NotNil(t, entry)
	must.Eq(t, spec.Limits[0].Hash, entry.Hash)
	must.NotNil(t, usage.Used[spec.Limits[0].HashKey()])
	must.Nil(t, usage.RegionUsage("other"))

	entry.SetUsageResources(QuotaResources{CPU: 10, MemoryMB: 20, MemoryMaxMB: 30, Allocations: 2})
	cp := usage.Copy()
	cp.RegionUsage("global").SetUsageResources(QuotaResources{})
	must.Eq(t, QuotaResources{CPU: 10, MemoryMB: 20, MemoryMaxMB: 30, Allocations: 2}, entry.UsageResources())
}
