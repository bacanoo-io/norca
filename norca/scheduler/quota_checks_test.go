// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"os"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// quotaOpenFinding skips a test that shows an open finding of the scheduler
// review. NORCA_REVIEW_RED=1 runs it, to see it fail.
func quotaOpenFinding(t *testing.T, id, what string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skipf("open finding %s: %s", id, what)
	}
}

// quotaSetLimit writes the quota of the namespace again with another limit.
func quotaSetLimit(t *testing.T, h *Harness, ns *structs.Namespace, limit *structs.QuotaLimit) {
	t.Helper()
	limit.Region = "global"
	spec := &structs.QuotaSpec{Name: ns.Quota, Limits: []*structs.QuotaLimit{limit}}
	must.NoError(t, h.State.UpsertQuotaSpecs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.QuotaSpec{spec}))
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

func quotaRun(t *testing.T, h *Harness, factory Factory, job *structs.Job) {
	t.Helper()
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	must.NoError(t, h.Process(factory, quotaRegisterEval(t, h, job)))
}

// TestQuotaIterator_Limits_Table: how many of 4 allocations with 500 MHz and
// 256 MB are placed: floor(limit / size), 0 is unlimited, below 0 is nothing.
func TestQuotaIterator_Limits_Table(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name   string
		limit  structs.QuotaLimit
		placed int
	}{
		{"no limit", structs.QuotaLimit{}, 4},
		{"zero", structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 0}, Allocations: pointer.Of(0)}, 4},
		{"1 MHz", structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1}}, 0},
		{"one short of two", structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 999}}, 1},   // 999/500
		{"exactly two", structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1000}}, 2},       // 1000/500
		{"one more than two", structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1001}}, 2}, // 1001/500
		{"memory", structs.QuotaLimit{RegionLimit: &structs.Resources{MemoryMB: 768}}, 3},        // 768/256
		{"memory_max is the memory", structs.QuotaLimit{RegionLimit: &structs.Resources{MemoryMaxMB: 511}}, 1},
		{"one allocation", structs.QuotaLimit{Allocations: pointer.Of(1)}, 1},
		{"smallest wins", structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1500, MemoryMB: 512}, Allocations: pointer.Of(4)}, 2},
		{"disallowed", structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: -1}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, ns := quotaHarness(t, &tc.limit)
			quotaRun(t, h, NewServiceScheduler, quotaSmallJob(ns, 4))
			must.Eq(t, structs.QuotaResources{CPU: int64(500 * tc.placed), MemoryMB: int64(256 * tc.placed),
				MemoryMaxMB: int64(256 * tc.placed), Allocations: int64(tc.placed)}, quotaUsedNow(t, h, ns))
			must.Eq(t, tc.placed < 4, len(h.CreateEvals) == 1)
		})
	}
}

// TestQuotaIterator_BlockedEvalNamesClasses shows the state that SR4-001
// needs: an evaluation blocked by the quota that names a node class its job
// cannot use.
func TestQuotaIterator_BlockedEvalNamesClasses(t *testing.T) {
	ci.Parallel(t)
	h, ns := quotaHarness(t, &structs.QuotaLimit{Allocations: pointer.Of(1)})
	other := mock.Node()
	other.Attributes["arch"] = "arm64"
	must.NoError(t, other.ComputeClass())
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), other))
	job := quotaSmallJob(ns, 2)
	job.Constraints = []*structs.Constraint{{LTarget: "${attr.arch}", RTarget: "x86", Operand: "="}}
	// A spread makes the scheduler look at every node.
	job.Spreads = []*structs.Spread{{Attribute: "${node.datacenter}", Weight: 50}}
	quotaRun(t, h, NewServiceScheduler, job)
	must.Len(t, 1, h.CreateEvals)
	blocked := h.CreateEvals[0]
	must.Eq(t, ns.Quota, blocked.QuotaLimitReached)
	must.False(t, blocked.EscapedComputedClass)
	eligible, ok := blocked.ClassEligibility[other.ComputedClass]
	must.True(t, ok)
	must.False(t, eligible)
}

// The documentation says that what keeps the usage of an over-committed
// quota is allowed, for example after the limit was lowered. The job uses
// 3 * 500 = 1500 MHz, the limit goes down to 1000, and the job would use 1500
// again after the change.
func TestQuotaIterator_UpdateOverLoweredLimit(t *testing.T) {
	ci.Parallel(t)
	// current counts the allocations that run with the last version of the job.
	current := func(t *testing.T, h *Harness, job *structs.Job) (n int) {
		stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		for _, a := range allocs {
			if a.DesiredStatus == structs.AllocDesiredStatusRun && a.Job.Version == stored.Version {
				n++
			}
		}
		return n
	}
	setup := func(t *testing.T, limit int) (*Harness, *structs.Job) {
		h, ns := quotaHarness(t, &structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1500}})
		job := quotaSmallJob(ns, 3)
		quotaRun(t, h, NewServiceScheduler, job)
		must.Eq(t, 3, current(t, h, job))
		quotaSetLimit(t, h, ns, &structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: limit}})
		return h, job
	}
	changes := map[string]func(*testing.T, *Harness, *structs.Job){
		"in place": func(t *testing.T, h *Harness, job *structs.Job) {
			next := job.Copy()
			next.Priority++
			quotaRun(t, h, NewServiceScheduler, next)
		},
		"destructive": func(t *testing.T, h *Harness, job *structs.Job) {
			next := job.Copy()
			next.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
			quotaRun(t, h, NewServiceScheduler, next)
		},
		"drain": func(t *testing.T, h *Harness, job *structs.Job) {
			allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
			must.NoError(t, err)
			must.NoError(t, h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, h.NextIndex(),
				map[string]*structs.DesiredTransition{allocs[0].ID: {Migrate: pointer.Of(true)}}, nil))
			must.NoError(t, h.Process(NewServiceScheduler, quotaRegisterEval(t, h, job)))
		},
	}
	for name, change := range changes {
		for _, limit := range []int{1500, 1000} { // 1500 is the control
			t.Run(fmt.Sprint(name, " limit ", limit), func(t *testing.T) {
				h, job := setup(t, limit)
				change(t, h, job)
				must.Eq(t, 3, current(t, h, job))
			})
		}
	}
	// What needs more than now waits.
	for name, grow := range map[string]func(*structs.TaskGroup){
		"one more":       func(tg *structs.TaskGroup) { tg.Count = 4 },
		"larger ones":    func(tg *structs.TaskGroup) { tg.Tasks[0].Resources.CPU = 600 },
		"fewer, larger":  func(tg *structs.TaskGroup) { tg.Count, tg.Tasks[0].Resources.CPU = 2, 800 },
		"less, one more": func(tg *structs.TaskGroup) { tg.Count, tg.Tasks[0].Resources.CPU = 4, 400 },
	} {
		t.Run(name, func(t *testing.T) {
			h, job := setup(t, 1000)
			next := job.Copy()
			grow(next.TaskGroups[0])
			quotaRun(t, h, NewServiceScheduler, next)
			ns, err := h.State.NamespaceByName(nil, job.Namespace)
			must.NoError(t, err)
			used := quotaUsedNow(t, h, ns)
			must.LessEq(t, 1500, used.CPU)
			must.Len(t, 1, h.CreateEvals)
			must.Eq(t, ns.Quota, h.CreateEvals[0].QuotaLimitReached)
			t.Logf("%d of %d are of the new version, %d MHz in use", current(t, h, next), next.TaskGroups[0].Count, used.CPU)
		})
	}
}

// Red: a system job with reserved cores. The quota has room for 2 of 5
// allocations; the rest waits for the quota in a blocked evaluation, as it
// does for a system job without cores (TestQuotaIterator_SystemJob).
func TestQuotaIterator_SystemJobWithCores(t *testing.T) {
	quotaOpenFinding(t, "SR4-006", "a system job with cores does not wait for the quota")
	h, ns := quotaHarness(t, &structs.QuotaLimit{Allocations: pointer.Of(2)})
	iter, err := h.State.Nodes(nil)
	must.NoError(t, err)
	var nodes []*structs.Node
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		node := raw.(*structs.Node).Copy()
		node.NodeResources.Cpu.TotalCpuCores, node.NodeResources.Cpu.ReservableCpuCores = 4, []uint16{0, 1, 2, 3}
		nodes = append(nodes, node)
	}
	for _, node := range nodes {
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	}
	job := mock.SystemJob()
	job.Namespace = ns.Name
	job.TaskGroups[0].Tasks[0].Resources.CPU, job.TaskGroups[0].Tasks[0].Resources.Cores = 0, 1
	quotaRun(t, h, NewSystemScheduler, job)
	must.Eq(t, 2, quotaUsedNow(t, h, ns).Allocations)
	must.Len(t, 1, h.CreateEvals, must.Sprintf("queued: %v, failed groups: %d", h.Evals[0].QueuedAllocations, len(h.Evals[0].FailedTGAllocs)))
}

// Red: two tasks of 2^62 MHz each. The sum wraps, the group counts 0 MHz, and
// a quota of 1000 MHz lets all of them run.
func TestQuotaIterator_OverflowPassesTheQuota(t *testing.T) {
	quotaOpenFinding(t, "SR4-002", "a demand that overflows passes the quota")
	h, ns := quotaHarness(t, &structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1000}})
	job := quotaSmallJob(ns, 5)
	tg := job.TaskGroups[0]
	tg.Tasks[0].Resources.CPU = 1 << 62
	second := tg.Tasks[0].Copy()
	second.Name = "second"
	tg.Tasks = append(tg.Tasks, second)
	must.NoError(t, tg.Tasks[0].Resources.Validate())
	quotaRun(t, h, NewServiceScheduler, job)
	used := quotaUsedNow(t, h, ns)
	must.Zero(t, used.Allocations, must.Sprintf("%d allocations run, the quota shows %d of 1000 MHz", used.Allocations, used.CPU))
}

// Red: two sidecars of 2^62 MHz beside a main task of 500. The sidecars are
// added outside the maximum of the phases, so the sum is -2^63 + 500 and the
// usage of the whole quota goes below 0: a namespace that uses 1000 of 1000 MHz
// has room again.
func TestQuotaIterator_OverflowHidesOtherUsage(t *testing.T) {
	quotaOpenFinding(t, "SR4-002", "a demand that overflows passes the quota")
	h, ns := quotaHarness(t, &structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1000}})
	quotaRun(t, h, NewServiceScheduler, quotaSmallJob(ns, 2)) // 2 * 500
	must.Eq(t, 1000, quotaUsedNow(t, h, ns).CPU)
	job := quotaSmallJob(ns, 1)
	tg := job.TaskGroups[0]
	for _, name := range []string{"one", "two"} {
		side := tg.Tasks[0].Copy()
		side.Name, side.Resources.CPU = name, 1<<62
		side.Lifecycle = &structs.TaskLifecycleConfig{Hook: "prestart", Sidecar: true}
		tg.Tasks = append(tg.Tasks, side)
	}
	job.Canonicalize()
	must.NoError(t, job.Validate()) // nothing refuses the job before the scheduler
	quotaRun(t, h, NewServiceScheduler, job)
	quotaRun(t, h, NewServiceScheduler, quotaSmallJob(ns, 4))
	used := quotaUsedNow(t, h, ns)
	must.Eq(t, 2, used.Allocations, must.Sprintf("the quota shows %d of 1000 MHz", used.CPU))
}

// BenchmarkQuotaIterator_LargeJob places one job of many allocations with and
// without a quota: the check adds up the whole plan for every placement.
func BenchmarkQuotaIterator_LargeJob(b *testing.B) {
	for _, count := range []int{10, 100, 500, 1000, 2000} {
		for _, quota := range []bool{false, true} {
			b.Run(fmt.Sprintf("count=%d/quota=%v", count, quota), func(b *testing.B) {
				for b.Loop() {
					b.StopTimer()
					h := NewHarness(b)
					ns := &structs.Namespace{Name: "team"}
					if quota {
						spec := &structs.QuotaSpec{Name: "q", Limits: []*structs.QuotaLimit{{Region: "global",
							RegionLimit: &structs.Resources{CPU: 1 << 40}}}}
						must.NoError(b, h.State.UpsertQuotaSpecs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.QuotaSpec{spec}))
						ns.Quota = "q"
					}
					must.NoError(b, h.State.UpsertNamespaces(h.NextIndex(), []*structs.Namespace{ns}))
					for range 1000 {
						node := mock.Node()
						node.NodeResources.Cpu.CpuShares = 1 << 20
						node.NodeResources.Memory.MemoryMB = 1 << 20
						must.NoError(b, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
					}
					job := quotaSmallJob(ns, count)
					must.NoError(b, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
					eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: 50, Type: job.Type,
						TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID, Status: structs.EvalStatusPending}
					must.NoError(b, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
					b.StartTimer()
					must.NoError(b, h.Process(NewServiceScheduler, eval))
				}
			})
		}
	}
}
