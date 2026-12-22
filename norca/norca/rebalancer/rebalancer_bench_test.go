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
func largeRegion(b *testing.B, nodes, units int, refused, spread bool) StateReader {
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
	alloc := func(node *structs.Node, job *structs.Job, memory int64) *structs.Allocation {
		a := mock.Alloc()
		a.NodeID, a.Job, a.JobID = node.ID, job, job.ID
		a.Name = structs.AllocName(job.ID, a.TaskGroup, 0)
		allocRes(100, memory)(a)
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
			smallest := alloc(node, onEveryNode, 100)
			if refused {
				smallest.AllocatedResources.Shared.Ports = structs.AllocatedPorts{{Label: "http", Value: 8080, HostIP: "192.168.0.100"}}
			}
			allocs := []*structs.Allocation{smallest}
			for j := range perNode - 1 {
				allocs = append(allocs, alloc(node, jobs[(i*(perNode-1)+j)%len(jobs)], 200))
			}
			must.NoError(b, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), allocs))
		}
	}
	snap, err := store.Snapshot()
	must.NoError(b, err)
	return snap
}

// BenchmarkReconcile_LargeRegion measures one pass in dry run over a region
// with the default settings: with a plan found for the first candidate of a unit,
// and with the scheduler checks refusing every candidate, which is the longest a
// pass takes. The metric is how many candidates the scheduler checked: the
// budget of a pass ends before the last of 100 units. The build of the state is
// not in the time. Run it with -benchtime=1x, as a pass takes seconds. The rows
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
	} {
		name := fmt.Sprintf("nodes=%d/units=%d/%s", bc.nodes, bc.units, bc.result)
		b.Run(name, func(b *testing.B) {
			if bc.nodes > 1000 && os.Getenv("NORCA_BENCHMARK_LARGE_REGION") == "" {
				b.Skip("set NORCA_BENCHMARK_LARGE_REGION=1 to run it")
			}
			found := bc.result == "found"
			snap := largeRegion(b, bc.nodes, bc.units, !found, bc.result == "refused-spread")
			cfg := DefaultConfig()
			cfg.Enabled, cfg.DryRun = true, true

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
			must.Positive(b, simulated)
			b.ReportMetric(float64(simulated), "simulated")
		})
	}
}
