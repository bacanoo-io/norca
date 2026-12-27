// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// crowdedTargets is the max_target_utilization of a region with crowded nodes.
const crowdedTargets = 0.45

// largeRegion returns a snapshot of a region with nodes nodes in units
// datacenters of the same size. Each node runs 10 allocations and is used to
// about 25 %. The groups have 10 allocations; with spread they have one on every
// node of the unit and a spread over the nodes, and then a check looks at the
// count of every node.
//
// With refused the smallest allocation of a node has a static port that every
// node uses. The scheduler checks then refuse every candidate, and only after
// all its allocations were checked on every target, so a pass uses its whole
// budget.
//
// With crowded that allocation needs more CPU than a node has left at crowdedTargets.
// The checks of CPU and memory refuse every candidate then, and only at its last
// allocation.
func largeRegion(b *testing.B, nodes, units int, refused, spread, crowded bool) StateReader {
	b.Helper()
	store, _ := largeRegionStore(b, nodes, units, refused, spread, crowded)
	snap, err := store.Snapshot()
	must.NoError(b, err)
	return snap
}

// largeRegionStore is largeRegion with the store, and what returns the next
// index of a write.
func largeRegionStore(b *testing.B, nodes, units int, refused, spread, crowded bool) (*state.StateStore, func() uint64) {
	b.Helper()
	const perNode = 10

	store := state.TestStateStore(b)
	index := uint64(1000)
	next := func() uint64 { index++; return index }
	addJob := func(id, dc string, mut ...func(*structs.Job)) *structs.Job {
		job := newJob(id, mut...)
		job.Datacenters = []string{dc}
		if spread {
			job.TaskGroups[0].Spreads = []*structs.Spread{{Attribute: "${node.unique.name}", Weight: 100}}
		}
		must.NoError(b, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))
		stored, err := store.JobByID(nil, job.Namespace, job.ID)
		must.NoError(b, err)
		return stored
	}
	alloc := func(node *structs.Node, job *structs.Job, cpu, memory int64) *structs.Allocation {
		a := mock.Alloc()
		a.NodeID, a.Job, a.JobID = node.ID, job, job.ID
		a.Name = structs.AllocName(job.ID, a.TaskGroup, 0)
		allocRes(cpu, memory)(a)
		a.AllocatedResources.Tasks["web"].Networks = nil
		return a
	}

	size := nodes / units
	for u := range units {
		dc := fmt.Sprintf("dc%d", u)
		count := func(n int) func(*structs.Job) {
			return func(j *structs.Job) { j.TaskGroups[0].Count = n }
		}
		first := []func(*structs.Job){count(size)}
		if refused {
			first = append(first, staticPort)
		}
		onEveryNode := addJob("first-"+dc, dc, first...)
		perGroup := 10
		if spread {
			perGroup = size
		}
		jobs := make([]*structs.Job, size*(perNode-1)/perGroup)
		for i := range jobs {
			jobs[i] = addJob(fmt.Sprintf("job-%s-%d", dc, i), dc, count(perGroup))
		}
		for i := range size {
			node := mock.Node()
			node.Name, node.Datacenter = fmt.Sprintf("%s-%d", dc, i), dc
			must.NoError(b, store.UpsertNode(structs.MsgTypeTestSetup, next(), node))
			cpu := int64(100)
			if crowded {
				cpu = 500
			}
			smallest := alloc(node, onEveryNode, cpu, 100)
			if refused {
				smallest.AllocatedResources.Shared.Ports = structs.AllocatedPorts{{Label: "http", Value: 8080, HostIP: "192.168.0.100"}}
			}
			allocs := []*structs.Allocation{smallest}
			for j := range perNode - 1 {
				allocs = append(allocs, alloc(node, jobs[(i*(perNode-1)+j)%len(jobs)], 100, 200))
			}
			must.NoError(b, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), allocs))
		}
	}
	return store, next
}

// addWork stores n jobs in dc0 whose only group, which asks for cpu MHz, is
// blocked. Each group misses one allocation and has outdated ones of the version
// before on nodes that take no other work.
func addWork(b *testing.B, store *state.StateStore, next func() uint64, n, cpu, outdated int) {
	b.Helper()
	var holders []*structs.Node
	for i := range outdated / 100 {
		node := mock.Node()
		node.Name, node.Datacenter = fmt.Sprintf("holder-%d", i), "dc1"
		node.SchedulingEligibility = structs.NodeSchedulingIneligible
		must.NoError(b, store.UpsertNode(structs.MsgTypeTestSetup, next(), node))
		holders = append(holders, node)
	}
	for i := range n {
		id := fmt.Sprintf("blocked-%d", i)
		versions := []int{cpu}
		if outdated > 0 {
			versions = []int{cpu - 1, cpu}
		}
		var stored *structs.Job
		for v, cpu := range versions {
			job := newJob(id, func(j *structs.Job) {
				j.Datacenters = []string{"dc0", "dc1"}
				j.Update = structs.UpdateStrategy{}
				tg := j.TaskGroups[0]
				tg.Count, tg.Update = outdated+1, nil
				tg.Tasks[0].Resources.CPU = cpu
			})
			must.NoError(b, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))
			var err error
			stored, err = store.JobByID(nil, job.Namespace, job.ID)
			must.NoError(b, err)
			if v > 0 {
				continue
			}
			allocs := make([]*structs.Allocation, 0, outdated)
			for a := range outdated {
				alloc := mock.Alloc()
				alloc.NodeID, alloc.Job, alloc.JobID = holders[a/100].ID, stored, stored.ID
				alloc.Name = structs.AllocName(stored.ID, alloc.TaskGroup, uint(a))
				alloc.AllocatedResources.Tasks["web"].Networks = nil
				allocs = append(allocs, alloc)
			}
			must.NoError(b, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), allocs))
		}
		eval := mock.BlockedEval()
		eval.Namespace, eval.JobID, eval.Type = stored.Namespace, stored.ID, stored.Type
		eval.FailedTGAllocs = map[string]*structs.AllocMetric{stored.TaskGroups[0].Name: {}}
		must.NoError(b, store.UpsertEvals(structs.MsgTypeTestSetup, next(), []*structs.Evaluation{eval}))
	}
}

// BenchmarkBuildView_Blocked measures the build of the view of 1000 nodes with
// 100000 stored evaluations, 100 of them blocked. Trigger "fragmentation" does
// not read them, so the difference is what the read of the blocked work costs.
func BenchmarkBuildView_Blocked(b *testing.B) {
	store, next := largeRegionStore(b, 1000, 1, false, false, false)
	const batch = 1000
	for range (100_000 - 100) / batch {
		evals := make([]*structs.Evaluation, batch)
		for i := range evals {
			evals[i] = mock.Eval()
			evals[i].Status = structs.EvalStatusComplete
		}
		must.NoError(b, store.UpsertEvals(structs.MsgTypeTestSetup, next(), evals))
	}
	addWork(b, store, next, 100, 3500, 0)
	snap, err := store.Snapshot()
	must.NoError(b, err)

	for _, trigger := range []string{TriggerFragmentation, TriggerBlocked} {
		b.Run("trigger="+trigger, func(b *testing.B) {
			cfg := DefaultConfig()
			cfg.Trigger = trigger
			var v *View
			for b.Loop() {
				v, err = BuildView(b.Context(), snap, cfg, viewNow)
				must.NoError(b, err)
			}
			must.Eq(b, trigger == TriggerBlocked, len(v.Blocked) == 100)
		})
	}
}

// BenchmarkReconcile_BlockedWork measures one pass in dry run over 1000 nodes
// with 10 blocked works that fit no node, which is the longest a pass takes with
// TriggerBlocked. The groups have no other allocation, or 1000 of an older
// version, which the scheduler looks at for each check of the group.
func BenchmarkReconcile_BlockedWork(b *testing.B) {
	for _, outdated := range []int{0, 1000} {
		b.Run(fmt.Sprintf("outdated=%d", outdated), func(b *testing.B) {
			store, next := largeRegionStore(b, 1000, 1, false, false, false)
			addWork(b, store, next, maxUnitWork, 5000, outdated)
			snap, err := store.Snapshot()
			must.NoError(b, err)
			cfg := DefaultConfig()
			cfg.Enabled, cfg.DryRun, cfg.Trigger = true, true, TriggerBlocked

			checked := 0 // the candidates the budget had room for
			for b.Loop() {
				r, err := New(hclog.NewNullLogger(), cfg, &Deps{
					Snapshot: func() (StateReader, error) { return snap, nil },
					Applier:  &fakeApplier{},
				})
				must.NoError(b, err)
				st, err := r.Reconcile(context.Background(), snap)
				must.NoError(b, err)
				must.SliceEmpty(b, st.Plans)
				checked = 0
				for _, s := range st.Skips {
					if s.Simulated {
						checked++
					}
				}
			}
			must.Positive(b, checked)
			b.ReportMetric(float64(checked), "simulated")
		})
	}
}

// BenchmarkReconcile_LargeRegion measures one pass in dry run over a region
// with the default settings: with a plan found for the first candidate of a unit,
// and with the scheduler checks refusing every candidate, which is the longest a
// pass takes. The metric is how many candidates the scheduler checked: the
// budget of a pass ends before the last of 100 units. In a crowded region the checks
// of CPU and memory refuse every candidate, so the scheduler checks none. The build
// of the state is not in the time. Run it with -benchtime=1x, as a pass takes seconds. The rows
// with more than 1000 nodes run only with NORCA_BENCHMARK_LARGE_REGION=1.
func BenchmarkReconcile_LargeRegion(b *testing.B) {
	for _, bc := range []struct {
		nodes, units int
		result       string
	}{
		{1000, 1, "found"},
		{1000, 1, "refused"},
		{5000, 1, "found"},
		{5000, 1, "refused"},
		{5000, 5, "found"},
		{5000, 5, "refused"},
		{5000, 100, "found"},
		{5000, 100, "refused"},
		{5000, 5, "refused-spread"},
		{10000, 1, "found"},
		{10000, 1, "refused"},
		{1000, 1, "crowded"},
		{5000, 1, "crowded"},
		{10000, 1, "crowded"},
	} {
		name := fmt.Sprintf("nodes=%d/units=%d/%s", bc.nodes, bc.units, bc.result)
		b.Run(name, func(b *testing.B) {
			if bc.nodes > 1000 && os.Getenv("NORCA_BENCHMARK_LARGE_REGION") == "" {
				b.Skip("set NORCA_BENCHMARK_LARGE_REGION=1 to run it")
			}
			found, crowded := bc.result == "found", bc.result == "crowded"
			snap := largeRegion(b, bc.nodes, bc.units, !found && !crowded, bc.result == "refused-spread", crowded)
			cfg := DefaultConfig()
			cfg.Enabled, cfg.DryRun = true, true
			if crowded {
				cfg.MaxTargetUtilization = crowdedTargets
			}

			var st *Status
			simulated := 0 // the candidates checked by the scheduler
			for b.Loop() {
				r, err := New(hclog.NewNullLogger(), cfg, &Deps{
					Snapshot: func() (StateReader, error) { return snap, nil },
					Applier:  &fakeApplier{},
				})
				must.NoError(b, err)
				simulated = 0
				newSimulation := r.newSimulation
				r.newSimulation = func(s StateReader) Simulation { simulated++; return newSimulation(s) }
				st, err = r.Reconcile(context.Background(), snap)
				must.NoError(b, err)
			}

			if found {
				must.Len(b, simulated, st.Plans)
			} else {
				must.SliceEmpty(b, st.Plans)
			}
			must.Eq(b, crowded, simulated == 0)
			b.ReportMetric(float64(simulated), "simulated")
		})
	}
}
