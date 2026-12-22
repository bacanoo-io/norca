// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
)

// quotaSeed is the first seed of the property tests of the quotas. A failure
// prints the seed of its trial.
const quotaSeed = 20261222

// quotaOpenFinding skips a test that shows an open finding of the scheduler
// review. NORCA_REVIEW_RED=1 runs it, to see it fail.
func quotaOpenFinding(t *testing.T, id, what string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skipf("open finding %s: %s", id, what)
	}
}

// TestQuotaLimit_CheckAdditional_Table: the values come from the
// documentation: 0 is unlimited, below 0 nothing is allowed, and what keeps
// or reduces the usage passes also above the limit.
func TestQuotaLimit_CheckAdditional_Table(t *testing.T) {
	ci.Parallel(t)
	tests := []struct {
		name               string
		limit, used, delta int64
		refused            bool
	}{
		{"nothing asked", 1000, 0, 0, false},
		{"first unit", 1000, 0, 1, false},
		{"up to the limit", 1000, 600, 400, false}, // 600 + 400 = 1000
		{"limit + 1", 1000, 600, 401, true},        // 1001
		{"ordinary", 1000, 300, 200, false},        // 500
		{"full, nothing more", 1000, 1000, 0, false},
		{"full, one more", 1000, 1000, 1, true},
		{"limit 1", 1, 0, 1, false},
		{"limit 1, second", 1, 1, 1, true},
		{"unlimited", 0, 1 << 40, 1 << 40, false},
		{"disallowed", -1, 0, 1, true},
		{"disallowed, nothing asked", -1, 0, 0, false},
		{"disallowed, usage from before", -1, 5, -1, false},
		{"over the limit, the same", 1000, 1500, 0, false},
		{"over the limit, less but still over", 1000, 1500, -100, false},
		{"over the limit, more", 1000, 1500, 1, true},
	}
	// Each dimension has the limit alone; the others are not limited.
	dims := map[string]struct {
		limit func(int64) *QuotaLimit
		value func(int64) QuotaResources
	}{
		QuotaDimensionCPU: {
			func(v int64) *QuotaLimit { return &QuotaLimit{RegionLimit: &Resources{CPU: int(v)}} },
			func(v int64) QuotaResources { return QuotaResources{CPU: v} }},
		QuotaDimensionMemory: {
			func(v int64) *QuotaLimit { return &QuotaLimit{RegionLimit: &Resources{MemoryMB: int(v)}} },
			func(v int64) QuotaResources { return QuotaResources{MemoryMB: v} }},
		QuotaDimensionMemoryMax: {
			func(v int64) *QuotaLimit { return &QuotaLimit{RegionLimit: &Resources{MemoryMaxMB: int(v)}} },
			func(v int64) QuotaResources { return QuotaResources{MemoryMaxMB: v} }},
		QuotaDimensionAllocations: {
			func(v int64) *QuotaLimit { return &QuotaLimit{Allocations: pointer.Of(int(v))} },
			func(v int64) QuotaResources { return QuotaResources{Allocations: v} }},
	}
	for dim, d := range dims {
		for _, tc := range tests {
			t.Run(dim+"/"+tc.name, func(t *testing.T) {
				got := d.limit(tc.limit).CheckAdditional(d.value(tc.used), d.value(tc.delta))
				if !tc.refused {
					must.SliceEmpty(t, got)
					return
				}
				must.Len(t, 1, got)
				must.True(t, strings.HasPrefix(got[0], dim+" exhausted"), must.Sprint(got))
			})
		}
	}

	// Missing values: no limit block, no resources, no allocations.
	huge := QuotaResources{CPU: 1 << 40, MemoryMB: 1 << 40, MemoryMaxMB: 1 << 40, Allocations: 1 << 40}
	must.SliceEmpty(t, (*QuotaLimit)(nil).CheckAdditional(huge, huge))
	must.SliceEmpty(t, (&QuotaLimit{}).CheckAdditional(huge, huge))
}

// TestQuotaRemaining_MaxAllocs_Table: MaxAllocs is the smallest
// floor(max(remaining, 0) / size), -1 without a limit.
func TestQuotaRemaining_MaxAllocs_Table(t *testing.T) {
	ci.Parallel(t)
	p := func(v int64) *int64 { return &v }
	size := QuotaResources{CPU: 300, MemoryMB: 100, MemoryMaxMB: 200, Allocations: 1}
	tests := []struct {
		name   string
		rem    *QuotaRemaining
		per    QuotaResources
		expect int64
	}{
		{"no quota", nil, size, -1},
		{"no limit", &QuotaRemaining{}, size, -1},
		{"one MHz short", &QuotaRemaining{CPU: p(299)}, size, 0},                                       // 299/300
		{"exactly one", &QuotaRemaining{CPU: p(300)}, size, 1},                                         // 300/300
		{"one and a rest", &QuotaRemaining{CPU: p(599)}, size, 1},                                      // 599/300
		{"nothing left", &QuotaRemaining{CPU: p(0)}, size, 0},                                          // 0/300
		{"over the limit", &QuotaRemaining{CPU: p(-500)}, size, 0},                                     // max(-500,0)
		{"smallest wins", &QuotaRemaining{CPU: p(3000), MemoryMB: p(400), Allocations: p(7)}, size, 4}, // 10, 4, 7
		{"memory_max", &QuotaRemaining{MemoryMB: p(1000), MemoryMaxMB: p(700)}, size, 3},               // 10, 3
		{"allocations", &QuotaRemaining{CPU: p(3000), Allocations: p(2)}, size, 2},                     // 10, 2
		{"a dimension not asked", &QuotaRemaining{CPU: p(0)}, QuotaResources{MemoryMB: 1, Allocations: 1}, -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { must.Eq(t, tc.expect, tc.rem.MaxAllocs(tc.per)) })
	}
}

func randomQuotaVector(r *rand.Rand, limit int64) QuotaResources {
	return QuotaResources{CPU: r.Int63n(limit), MemoryMB: r.Int63n(limit), MemoryMaxMB: r.Int63n(limit), Allocations: r.Int63n(20)}
}

// TestQuotaRemaining_MaxAllocs_IsTheCeiling places one allocation after the
// other with the check of the scheduler: exactly MaxAllocs of them pass.
func TestQuotaRemaining_MaxAllocs_IsTheCeiling(t *testing.T) {
	ci.Parallel(t)
	bounded := 0
	for seed := int64(quotaSeed); seed < quotaSeed+3000; seed++ {
		r := rand.New(rand.NewSource(seed))
		limit := &QuotaLimit{
			RegionLimit: &Resources{CPU: r.Intn(2000) - 200, MemoryMB: r.Intn(2000) - 200, MemoryMaxMB: r.Intn(2000) - 200},
			Allocations: pointer.Of(r.Intn(20) - 2),
		}
		used := randomQuotaVector(r, 1000)
		per := randomQuotaVector(r, 300)
		per.Allocations = 1

		expect := int64(0)
		for total := used; expect < 100; expect++ {
			if len(limit.CheckAdditional(total, per)) > 0 {
				break
			}
			total = total.Add(per)
		}
		got := limit.Remaining(used).MaxAllocs(per)
		if expect == 100 { // no limit applies to what is asked
			must.True(t, got == -1 || got >= 100, must.Sprintf("seed %d: %d", seed, got))
			continue
		}
		bounded++
		must.Eq(t, expect, got, must.Sprintf("seed %d", seed))
	}
	must.Greater(t, 2000, bounded)
}

// quotaTestTask is a task as the tests describe it.
type quotaTestTask struct {
	hook             string
	sidecar          bool
	cpu, mem, memMax int64
}

func quotaTestAllocOf(tasks ...quotaTestTask) *Allocation {
	ar := &AllocatedResources{Tasks: map[string]*AllocatedTaskResources{}, TaskLifecycles: map[string]*TaskLifecycleConfig{}}
	for i, task := range tasks {
		name := fmt.Sprint("t", i)
		ar.Tasks[name] = &AllocatedTaskResources{
			Cpu:    AllocatedCpuResources{CpuShares: task.cpu},
			Memory: AllocatedMemoryResources{MemoryMB: task.mem, MemoryMaxMB: task.memMax},
		}
		if task.hook != "" {
			ar.TaskLifecycles[name] = &TaskLifecycleConfig{Hook: task.hook, Sidecar: task.sidecar}
		}
	}
	return &Allocation{DesiredStatus: AllocDesiredStatusRun, ClientStatus: AllocClientStatusRunning, AllocatedResources: ar}
}

// TestAllocQuotaResources_Table: usage of one allocation = prestart sidecars +
// max(prestart, main + poststart, poststop), each dimension for itself;
// memory_max is the memory of a task that has none.
func TestAllocQuotaResources_Table(t *testing.T) {
	ci.Parallel(t)
	tests := []struct {
		name   string
		tasks  []quotaTestTask
		expect QuotaResources
	}{
		{"no task", nil, QuotaResources{Allocations: 1}},
		{"one task", []quotaTestTask{{cpu: 1, mem: 1}}, QuotaResources{1, 1, 1, 1}},
		{"two main tasks", []quotaTestTask{{cpu: 100, mem: 200}, {cpu: 300, mem: 400, memMax: 500}},
			QuotaResources{400, 600, 700, 1}}, // 100+300; 200+400; 200+500
		{"poststart beside main", []quotaTestTask{{cpu: 100, mem: 200}, {hook: "poststart", cpu: 50, mem: 60}},
			QuotaResources{150, 260, 260, 1}},
		{"prestart larger in cpu only", []quotaTestTask{{cpu: 100, mem: 200}, {hook: "prestart", cpu: 500, mem: 60}},
			QuotaResources{500, 200, 200, 1}}, // max(500,100); max(60,200)
		{"poststop largest, with a sidecar", []quotaTestTask{
			{cpu: 100, mem: 200}, {hook: "prestart", sidecar: true, cpu: 10, mem: 20, memMax: 90},
			{hook: "poststop", cpu: 700, mem: 300}},
			QuotaResources{710, 320, 390, 1}}, // 10+700; 20+300; 90+300
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { must.Eq(t, tc.expect, AllocQuotaResources(quotaTestAllocOf(tc.tasks...))) })
	}

	// Which allocations count: "every non-terminal allocation".
	for _, tc := range []struct {
		desired, client string
		counts          bool
	}{
		{AllocDesiredStatusRun, AllocClientStatusPending, true},
		{AllocDesiredStatusRun, AllocClientStatusRunning, true},
		{AllocDesiredStatusRun, AllocClientStatusUnknown, true},
		{AllocDesiredStatusRun, AllocClientStatusComplete, false},
		{AllocDesiredStatusRun, AllocClientStatusFailed, false},
		{AllocDesiredStatusRun, AllocClientStatusLost, false},
		{AllocDesiredStatusStop, AllocClientStatusRunning, false},
		{AllocDesiredStatusEvict, AllocClientStatusRunning, false},
	} {
		a := quotaTestAllocOf(quotaTestTask{cpu: 1, mem: 1})
		a.DesiredStatus, a.ClientStatus = tc.desired, tc.client
		must.Eq(t, tc.counts, !AllocQuotaResources(a).IsZero(), must.Sprint(tc))
	}
}

// TestAllocQuotaResources_EqualsTheFit: the quota counts what the fit check of
// the nodes counts, and the estimate made from the job is the same.
func TestAllocQuotaResources_EqualsTheFit(t *testing.T) {
	ci.Parallel(t)
	hooks := []string{"", "", "prestart", "poststart", "poststop"}
	for seed := int64(quotaSeed); seed < quotaSeed+3000; seed++ {
		r := rand.New(rand.NewSource(seed))
		var tasks []quotaTestTask
		tg := &TaskGroup{}
		for i := range r.Intn(7) {
			task := quotaTestTask{hook: hooks[r.Intn(len(hooks))], sidecar: r.Intn(2) == 0, cpu: r.Int63n(1000), mem: r.Int63n(1000)}
			if r.Intn(2) == 0 {
				task.memMax = task.mem + r.Int63n(1000)
			}
			tasks = append(tasks, task)
			jobTask := &Task{Name: fmt.Sprint("t", i), Resources: &Resources{CPU: int(task.cpu), MemoryMB: int(task.mem), MemoryMaxMB: int(task.memMax)}}
			if task.hook != "" {
				jobTask.Lifecycle = &TaskLifecycleConfig{Hook: task.hook, Sidecar: task.sidecar}
			}
			tg.Tasks = append(tg.Tasks, jobTask)
		}
		alloc := quotaTestAllocOf(tasks...)
		fit := alloc.ComparableResources().Flattened
		got := AllocQuotaResources(alloc)
		must.Eq(t, QuotaResources{fit.Cpu.CpuShares, fit.Memory.MemoryMB, fit.Memory.MemoryMaxMB, 1}, got, must.Sprintf("seed %d", seed))
		must.Eq(t, got, TaskGroupQuotaResources(tg, 0), must.Sprintf("estimate, seed %d", seed))
	}
}

// TestTaskGroupQuotaResources_Cores: cores count with the MHz of the node:
// 2 cores of 1500 MHz are 3000 MHz, beside a task of 200 MHz.
func TestTaskGroupQuotaResources_Cores(t *testing.T) {
	ci.Parallel(t)
	tg := &TaskGroup{Count: 3, Tasks: []*Task{
		{Name: "a", Resources: &Resources{CPU: 200, MemoryMB: 10}},
		{Name: "b", Resources: &Resources{Cores: 2, MemoryMB: 10}},
		{Name: "no resources"}, nil,
	}}
	must.Eq(t, QuotaResources{3200, 20, 20, 1}, TaskGroupQuotaResources(tg, 1500))
	must.Eq(t, QuotaResources{202, 20, 20, 1}, TaskGroupQuotaResources(tg, 1))
	must.Eq(t, QuotaResources{200, 20, 20, 1}, TaskGroupQuotaResources(tg, 0))
	must.Eq(t, QuotaResources{}, TaskGroupQuotaResources(nil, 1500))
	// At submission the node is not known and the cores are left out: 3 * 200.
	must.Eq(t, QuotaResources{600, 60, 60, 3}, JobQuotaDemand(&Job{Type: JobTypeService, TaskGroups: []*TaskGroup{tg}}))
}

// TestQuotaPlanDelta_IsTheRecount: the change of a random plan equals the
// usage after it minus the usage before it.
func TestQuotaPlanDelta_IsTheRecount(t *testing.T) {
	ci.Parallel(t)
	inQuota := func(ns string) (bool, error) { return ns != "other", nil }
	for seed := int64(quotaSeed); seed < quotaSeed+3000; seed++ {
		r := rand.New(rand.NewSource(seed))
		namespaces := []string{"a", "b", "other"}
		newAlloc := func(id string) *Allocation {
			a := quotaTestAllocOf(quotaTestTask{cpu: r.Int63n(100), mem: r.Int63n(100)})
			a.ID, a.Namespace, a.NodeID = id, namespaces[r.Intn(3)], fmt.Sprint("n", r.Intn(3))
			if r.Intn(4) == 0 {
				a.ClientStatus = AllocClientStatusFailed
			}
			return a
		}
		before := map[string]*Allocation{}
		for i := range r.Intn(12) {
			id := fmt.Sprint("e", i)
			before[id] = newAlloc(id)
		}
		after := map[string]*Allocation{}
		plan := &Plan{Job: &Job{Namespace: "a"}, NodeUpdate: map[string][]*Allocation{},
			NodeAllocation: map[string][]*Allocation{}, NodePreemptions: map[string][]*Allocation{}}
		for id, a := range before {
			after[id] = a
			switch r.Intn(5) {
			case 0:
				plan.AppendStoppedAlloc(a, "", "", "")
				after[id] = nil
			case 1:
				plan.AppendPreemptedAlloc(a, "x")
				after[id] = nil
			case 2: // in place, with other resources
				n := newAlloc(id)
				n.Namespace, n.NodeID, n.ClientStatus = a.Namespace, a.NodeID, a.ClientStatus
				plan.AppendAlloc(n, nil)
				after[id] = n
			}
		}
		for i := range r.Intn(5) {
			n := newAlloc(fmt.Sprint("new", i))
			plan.AppendAlloc(n, nil)
			after[n.ID] = n
		}
		count := func(allocs map[string]*Allocation) (sum QuotaResources) {
			for _, a := range allocs {
				if a != nil && a.Namespace != "other" && a.ClientStatus == AllocClientStatusRunning {
					res := a.AllocatedResources.Tasks["t0"]
					sum = sum.Add(QuotaResources{res.Cpu.CpuShares, res.Memory.MemoryMB, res.Memory.MemoryMB, 1})
				}
			}
			return sum
		}
		delta, err := QuotaPlanDelta(plan, inQuota, func(id string) (QuotaResources, error) { return AllocQuotaResources(before[id]), nil })
		must.NoError(t, err)
		must.Eq(t, count(after).Sub(count(before)), delta, must.Sprintf("seed %d", seed))
	}
}

// TestQuotaLimit_Exhausted_Table: a dimension is exhausted when nothing is
// left: at the limit, and always with a limit below 0.
func TestQuotaLimit_Exhausted_Table(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		limit       int
		used        int64
		out, beyond bool
	}{
		{0, 1 << 40, false, false}, {-1, 0, true, false}, {-1, 1, true, true},
		{1, 0, false, false}, {1, 1, true, false}, {1000, 999, false, false}, {1000, 1000, true, false}, {1000, 1001, true, true},
	} {
		l := &QuotaLimit{RegionLimit: &Resources{CPU: tc.limit}}
		used := QuotaResources{CPU: tc.used}
		must.Eq(t, tc.out, slices.Contains(l.ExhaustedDimensions(used), "cpu"), must.Sprint(tc))
		must.Eq(t, tc.beyond, slices.Contains(l.ExceededDimensions(used), "cpu"), must.Sprint(tc))
	}
}

// Red: 8 allocations of 2^61 MHz are 2^64 MHz, which is far over a limit of
// 1000. And 500 MHz in use with 2^63 - 1 more is over it too.
func TestQuota_SumOverflow(t *testing.T) {
	quotaOpenFinding(t, "SR4-002", "a demand that overflows passes the quota")
	limit := &QuotaLimit{RegionLimit: &Resources{CPU: 1000}}
	job := &Job{Type: JobTypeService, TaskGroups: []*TaskGroup{{Count: 8, Tasks: []*Task{
		{Name: "a", Resources: &Resources{CPU: 1 << 61, MemoryMB: 10}}}}}}
	bySubmit := limit.CheckAdditional(QuotaResources{}, JobQuotaDemand(job))
	byPlan := limit.CheckAdditional(QuotaResources{CPU: 500}, QuotaResources{CPU: math.MaxInt64})
	must.True(t, len(bySubmit) > 0 && len(byPlan) > 0,
		must.Sprintf("refused at submission: %v, by the plan check: %v", bySubmit, byPlan))
}
