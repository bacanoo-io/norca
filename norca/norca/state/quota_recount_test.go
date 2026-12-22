// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"
	"math/rand"
	"os"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// quotaRecount sums the allocations of the namespaces of each quota, from the
// documentation and without the code of the quotas: every allocation that is
// not terminal counts; the tests here use one main task and one prestart
// task, so an allocation uses the larger of the two in each dimension.
func quotaRecount(t *testing.T, s *StateStore) map[string]structs.QuotaResources {
	t.Helper()
	quotas := map[string]string{}
	nsIter, err := s.Namespaces(nil)
	must.NoError(t, err)
	for raw := nsIter.Next(); raw != nil; raw = nsIter.Next() {
		ns := raw.(*structs.Namespace)
		quotas[ns.Name] = ns.Quota
	}
	out := map[string]structs.QuotaResources{}
	allocs, err := s.Allocs(nil, SortDefault)
	must.NoError(t, err)
	for raw := allocs.Next(); raw != nil; raw = allocs.Next() {
		a := raw.(*structs.Allocation)
		quota := quotas[a.Namespace]
		if quota == "" || a.DesiredStatus != "run" {
			continue
		}
		if a.ClientStatus != "pending" && a.ClientStatus != "running" && a.ClientStatus != "unknown" {
			continue
		}
		sum := out[quota]
		main, init := a.AllocatedResources.Tasks["web"], a.AllocatedResources.Tasks["init"]
		memMax := func(m structs.AllocatedMemoryResources) int64 {
			if m.MemoryMaxMB == 0 {
				return m.MemoryMB
			}
			return m.MemoryMaxMB
		}
		sum.CPU += max(main.Cpu.CpuShares, init.Cpu.CpuShares)
		sum.MemoryMB += max(main.Memory.MemoryMB, init.Memory.MemoryMB)
		sum.MemoryMaxMB += max(memMax(main.Memory), memMax(init.Memory))
		sum.Allocations++
		out[quota] = sum
	}
	return out
}

// TestStateStore_QuotaUsage_IsTheRecount: after every write that touches
// allocations, namespaces or quotas the stored usage equals a recount.
func TestStateStore_QuotaUsage_IsTheRecount(t *testing.T) {
	ci.Parallel(t)
	seen := map[string]int{}
	for seed := int64(20261222); seed < 20261222+150; seed++ {
		quotaRecountTrial(t, seed, seen)
		if t.Failed() {
			t.Fatalf("failed with seed %d", seed)
		}
	}
	must.MapLen(t, 13, seen, must.Sprint(seen)) // every kind of write occurred
}

func quotaRecountTrial(t *testing.T, seed int64, seen map[string]int) {
	r := rand.New(rand.NewSource(seed))
	s := testStateStore(t)
	index := uint64(100)
	next := func() uint64 { index++; return index }

	quotaNames := []string{"q0", "q1", "q2"}
	spec := func(name string) *structs.QuotaSpec {
		out := &structs.QuotaSpec{Name: name, Limits: []*structs.QuotaLimit{{Region: "global",
			RegionLimit: &structs.Resources{CPU: r.Intn(5000) - 100, MemoryMB: r.Intn(5000)}, Allocations: pointer.Of(r.Intn(10))}}}
		if r.Intn(6) == 0 {
			out.Limits = nil // the region is not limited, nothing is tracked
		}
		out.Canonicalize()
		out.SetHash()
		return out
	}
	for _, name := range quotaNames {
		must.NoError(t, s.UpsertQuotaSpecs(structs.MsgTypeTestSetup, next(), []*structs.QuotaSpec{spec(name)}))
	}
	namespaces := []string{"a", "b", "c", "d"}
	setNamespace := func(name string) {
		ns := &structs.Namespace{Name: name}
		if r.Intn(4) != 0 {
			ns.Quota = quotaNames[r.Intn(len(quotaNames))]
		}
		ns.SetHash()
		must.NoError(t, s.UpsertNamespaces(next(), []*structs.Namespace{ns}))
	}
	jobs := map[string]*structs.Job{}
	addJob := func(ns string) {
		job := mock.Job()
		job.Namespace = ns
		must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))
		jobs[ns] = job
	}
	for _, ns := range namespaces {
		setNamespace(ns)
		addJob(ns)
	}
	node := mock.Node()
	must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, next(), node))

	resources := func() *structs.AllocatedResources {
		task := func() *structs.AllocatedTaskResources {
			tr := &structs.AllocatedTaskResources{Cpu: structs.AllocatedCpuResources{CpuShares: r.Int63n(1000)},
				Memory: structs.AllocatedMemoryResources{MemoryMB: r.Int63n(1000)}}
			if r.Intn(2) == 0 {
				tr.Memory.MemoryMaxMB = tr.Memory.MemoryMB + r.Int63n(100)
			}
			return tr
		}
		return &structs.AllocatedResources{
			Tasks:          map[string]*structs.AllocatedTaskResources{"web": task(), "init": task()},
			TaskLifecycles: map[string]*structs.TaskLifecycleConfig{"init": {Hook: "prestart"}},
		}
	}
	newAlloc := func(ns string) *structs.Allocation {
		job := jobs[ns]
		return &structs.Allocation{ID: uuid.Generate(), EvalID: uuid.Generate(), Namespace: ns, Job: job, JobID: job.ID,
			TaskGroup: "web", NodeID: node.ID, Name: job.ID + ".web[0]", DesiredStatus: "run", ClientStatus: "pending", AllocatedResources: resources()}
	}
	all := func() (out []*structs.Allocation) {
		iter, err := s.Allocs(nil, SortDefault)
		must.NoError(t, err)
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			out = append(out, raw.(*structs.Allocation))
		}
		r.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		return out
	}
	clientStates := []string{"running", "running", "unknown", "complete", "failed", "lost"}
	clientUpdate := func(a *structs.Allocation) *structs.Allocation {
		u := a.Copy()
		u.ClientStatus = clientStates[r.Intn(len(clientStates))]
		return u
	}

	for step := range 60 {
		ns := namespaces[r.Intn(len(namespaces))]
		allocs := all()
		var kind string
		switch n := r.Intn(14); {
		case n < 4: // a plan: places, stops, updates in place and preempts
			kind = "plan"
			req := &structs.ApplyPlanResultsRequest{AllocUpdateRequest: structs.AllocUpdateRequest{Job: jobs[ns]}}
			for range r.Intn(4) {
				req.AllocsUpdated = append(req.AllocsUpdated, newAlloc(ns))
			}
			for i, a := range allocs {
				if i > 5 {
					break
				}
				switch r.Intn(4) {
				case 0:
					diff := &structs.AllocationDiff{ID: a.ID, DesiredDescription: "stop"}
					if r.Intn(2) == 0 {
						diff.ClientStatus = "lost"
					}
					req.AllocsStopped = append(req.AllocsStopped, diff)
				case 1:
					req.AllocsPreempted = append(req.AllocsPreempted, &structs.AllocationDiff{ID: a.ID, PreemptedByAllocation: uuid.Generate()})
				case 2:
					if a.DesiredStatus == "run" && a.Namespace == ns {
						u := a.Copy()
						u.AllocatedResources = resources()
						if r.Intn(3) == 0 {
							u.ClientStatus = "unknown"
						}
						req.AllocsUpdated = append(req.AllocsUpdated, u)
					}
				}
			}
			if len(req.AllocsUpdated) > 0 && r.Intn(2) == 0 && len(allocs) > 0 {
				req.AllocsUpdated[0].PreviousAllocation = allocs[0].ID
			}
			must.NoError(t, s.UpsertPlanResults(structs.MsgTypeTestSetup, next(), req))
		case n == 4 || n == 5:
			kind = "client update"
			var updates []*structs.Allocation
			for _, a := range allocs[:min(3, len(allocs))] {
				updates = append(updates, clientUpdate(a))
			}
			if len(updates) > 1 {
				updates = append(updates, clientUpdate(updates[0])) // twice in one batch
			}
			must.NoError(t, s.UpdateAllocsFromClient(structs.MsgTypeTestSetup, next(), updates))
		case n == 6:
			kind = "garbage collection"
			if len(allocs) > 1 {
				must.NoError(t, s.DeleteEval(next(), nil, []string{allocs[0].ID, allocs[1].ID}, false))
			}
		case n == 7:
			kind = "namespace changed"
			setNamespace(ns)
		case n == 8:
			kind = "quota changed"
			must.NoError(t, s.UpsertQuotaSpecs(structs.MsgTypeTestSetup, next(), []*structs.QuotaSpec{spec(quotaNames[r.Intn(3)])}))
		case n == 9:
			kind = "job purged"
			must.NoError(t, s.DeleteJob(next(), ns, jobs[ns].ID))
			if r.Intn(2) == 0 {
				kind = "namespace deleted"
				must.NoError(t, s.DeleteNamespaces(next(), []string{ns}))
				must.Eq(t, quotaRecount(t, s), quotaStored(t, s), must.Sprintf("seed %d step %d after the deletion", seed, step))
				setNamespace(ns)
			}
			addJob(ns)
		case n == 10:
			kind = "desired transition"
			if len(allocs) > 0 {
				must.NoError(t, s.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, next(),
					map[string]*structs.DesiredTransition{allocs[0].ID: {Migrate: pointer.Of(true)}}, nil))
			}
		case n == 11:
			kind = "restore reconcile"
			req := &structs.RestoreReconcileRequest{Now: time.Now().UnixNano(), Stopped: []*structs.Allocation{newAlloc(ns)}}
			if len(allocs) > 2 {
				req.Lost = []string{allocs[0].ID, allocs[1].ID}
				req.ClientUpdates = []*structs.Allocation{clientUpdate(allocs[1]), clientUpdate(allocs[2])}
			}
			must.NoError(t, s.RestoreReconcile(structs.MsgTypeTestSetup, next(), req))
		case n == 12:
			kind = "upsert of allocations"
			must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, next(), []*structs.Allocation{newAlloc(ns), newAlloc(ns)}))
			seen["upsert"]++
		default:
			// A refused write changes nothing: a quota that does not exist.
			kind = "refused"
			must.Error(t, s.UpsertNamespaces(next(), []*structs.Namespace{{Name: ns, Quota: "missing"}}))
		}
		seen[kind]++
		must.Eq(t, quotaRecount(t, s), quotaStored(t, s), must.Sprintf("seed %d step %d after: %s", seed, step, kind))
	}
	seen["trial"]++
}

// quotaStored returns the stored usage of the quotas that use anything, with
// the recount in place of the ones that limit nothing here, which have none.
func quotaStored(t *testing.T, s *StateStore) map[string]structs.QuotaResources {
	t.Helper()
	recount := quotaRecount(t, s)
	out := map[string]structs.QuotaResources{}
	iter, err := s.QuotaUsages(nil, SortDefault)
	must.NoError(t, err)
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		usage := raw.(*structs.QuotaUsage)
		entry := usage.RegionUsage("global")
		if entry == nil {
			if r, ok := recount[usage.Name]; ok {
				out[usage.Name] = r
			}
			continue
		}
		if u := entry.UsageResources(); !u.IsZero() {
			out[usage.Name] = u
		} else if _, ok := recount[usage.Name]; ok {
			out[usage.Name] = u
		}
	}
	return out
}

// TestStateStore_QuotaVariables_Table: the limit is in MiB, the usage of all
// namespaces of the quota counts, and the usage shown is rounded up.
func TestStateStore_QuotaVariables_Table(t *testing.T) {
	ci.Parallel(t)
	const mib = 1 << 20
	s := testStateStore(t)
	spec := &structs.QuotaSpec{Name: "v", Limits: []*structs.QuotaLimit{{Region: "global", VariablesLimit: pointer.Of(2)}}}
	must.NoError(t, s.UpsertQuotaSpecs(structs.MsgTypeTestSetup, 10, []*structs.QuotaSpec{spec}))
	must.NoError(t, s.UpsertNamespaces(11, []*structs.Namespace{{Name: "a", Quota: "v"}, {Name: "b", Quota: "v"}}))
	index := uint64(20)
	set := func(ns, path string, size int) error {
		index++
		sv := mock.VariableEncrypted()
		sv.Namespace, sv.Path, sv.Data = ns, path, make([]byte, size)
		return s.VarSet(index, &structs.VarApplyStateRequest{Op: structs.VarOpSet, Var: sv}).Error
	}
	shown := func() int {
		usage, err := s.QuotaUsageByName(nil, "v")
		must.NoError(t, err)
		usage, err = s.QuotaUsageWithVariables(nil, usage)
		must.NoError(t, err)
		return *usage.RegionUsage("global").VariablesLimit
	}
	must.Eq(t, 0, shown())
	must.NoError(t, set("a", "x", 1))
	must.Eq(t, 1, shown()) // 1 byte: ceil(1 / 2^20)
	must.NoError(t, set("a", "x", mib))
	must.Eq(t, 1, shown())
	must.NoError(t, set("b", "y", mib)) // 2 MiB together: the limit
	must.Eq(t, 2, shown())
	must.ErrorContains(t, set("b", "z", 1), "exceeded") // the limit + 1 byte
	must.ErrorContains(t, set("a", "x", mib+1), "exceeded")
	must.NoError(t, set("a", "x", mib-1))
	must.NoError(t, set("b", "z", 1)) // the byte that became free
	must.Eq(t, 2, shown())

	// Over a lowered limit: less is allowed, more is not. Below 0: nothing.
	for _, limit := range []int{1, -1} {
		index++
		low := &structs.QuotaSpec{Name: "v", Limits: []*structs.QuotaLimit{{Region: "global", VariablesLimit: pointer.Of(limit)}}}
		must.NoError(t, s.UpsertQuotaSpecs(structs.MsgTypeTestSetup, index, []*structs.QuotaSpec{low}))
		must.Error(t, set("b", "z", 3))
		must.NoError(t, set("a", "x", mib/2+limit))
	}
}

// TestStateStore_QuotaVariables_IsTheRecount: the size kept per namespace
// equals the sum of the data of its Variables.
func TestStateStore_QuotaVariables_IsTheRecount(t *testing.T) {
	ci.Parallel(t)
	for seed := int64(20261222); seed < 20261222+50; seed++ {
		r := rand.New(rand.NewSource(seed))
		s := testStateStore(t)
		model := map[string]int{}
		for step := range 80 {
			sv := mock.VariableEncrypted()
			sv.Namespace, sv.Path, sv.Data = "default", fmt.Sprint(r.Intn(6)), make([]byte, r.Intn(5000))
			req := &structs.VarApplyStateRequest{Op: structs.VarOpSet, Var: sv}
			if r.Intn(3) == 0 {
				s.VarDelete(uint64(100+step), req)
				delete(model, sv.Path)
			} else {
				must.NoError(t, s.VarSet(uint64(100+step), req).Error)
				model[sv.Path] = len(sv.Data)
			}
			var want, got int64
			for _, n := range model {
				want += int64(n)
			}
			vq, err := s.VariablesQuotaByNamespace(nil, "default")
			must.NoError(t, err)
			if vq != nil {
				got = vq.Size
			}
			must.Eq(t, want, got, must.Sprintf("seed %d step %d", seed, step))
		}
	}
}

// Red: the documentation says QuotaFreed is published when a dimension that
// was exhausted becomes available again. A quota whose limit block is taken
// away limits nothing any more.
func TestEventsFromChanges_QuotaLimitRemoved(t *testing.T) {
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding SR4-011: no QuotaFreed when the limit block of an exhausted quota is removed")
	}
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()
	full := &structs.QuotaSpec{Name: "e", Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: -1}}}}
	must.NoError(t, s.UpsertQuotaSpecs(structs.QuotaSpecUpsertRequestType, 100, []*structs.QuotaSpec{full}))
	free := &structs.QuotaSpec{Name: "e"}
	must.NoError(t, s.UpsertQuotaSpecs(structs.QuotaSpecUpsertRequestType, 101, []*structs.QuotaSpec{free}))
	var types []string
	for _, e := range quotaEvents(WaitForEvents(t, s, 101, 1, time.Second)) {
		types = append(types, e.Type)
	}
	must.SliceContains(t, types, structs.TypeQuotaFreed)
}
