// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// simBenchPerJob is the number of allocations of every job of the cluster of
// simBenchCluster.
const simBenchPerJob = 10

// simBenchCluster stores 1000 nodes in 20 racks with 5000 allocations of 500
// jobs.
func simBenchCluster(b *testing.B) (*Harness, []*structs.Node) {
	b.Helper()
	const (
		numNodes = 1000
		numRacks = 20
		numJobs  = 500
		perJob   = simBenchPerJob
	)

	h := NewHarness(b)
	nodes := make([]*structs.Node, numNodes)
	for i := range nodes {
		nodes[i] = simNode(fmt.Sprintf("r%d", i%numRacks))
	}
	simUpsertNodes(b, h, nodes...)
	for j := range numJobs {
		var on []*structs.Node
		for i := range perJob {
			on = append(on, nodes[(j*perJob+i)*7%numNodes])
		}
		job := affinityJob(fmt.Sprintf("app-%d", j), perJob)
		job.Meta["tier"] = "back"
		upsertRunning(b, h, job, 100, on...)
	}
	return h, nodes
}

// simBenchCases are the jobs the benchmarks check.
var simBenchCases = []struct {
	name  string
	setup func(*structs.Job)
}{
	{name: "plain", setup: func(*structs.Job) {}},
	{
		name: "affinity and spread",
		setup: func(job *structs.Job) {
			job.Affinities = []*structs.Affinity{{LTarget: simRack, RTarget: "r1", Operand: "=", Weight: 50}}
			job.TaskGroups[0].Spreads = []*structs.Spread{{Attribute: simRack, Weight: 100}}
		},
	},
	{
		name: "separate",
		setup: func(job *structs.Job) {
			job.TaskGroups[0].Separate = []*structs.AllocAffinity{{
				Selector: map[string]string{"app": "app-1"}, Scope: "${node.unique.id}", Required: true,
			}}
		},
	},
	{
		// The rule counts the allocations of every job.
		name: "separate from all",
		setup: func(job *structs.Job) {
			job.TaskGroups[0].Separate = []*structs.AllocAffinity{{
				Selector: map[string]string{"tier": "back"}, Scope: simRack, Weight: 50,
			}}
		},
	},
}

// BenchmarkPlacementSim measures the checks of one allocation against 1, 100
// and 1000 targets, in the cluster of simBenchCluster. One operation is the
// preparation of the allocation and one check per target; ns/target is its time
// by target.
func BenchmarkPlacementSim(b *testing.B) {
	h, nodes := simBenchCluster(b)
	for _, tc := range simBenchCases {
		job := affinityJob("moving", simBenchPerJob)
		tc.setup(job)
		alloc := upsertRunning(b, h, job, 100, nodes[:simBenchPerJob]...)[0]
		snap, err := h.State.Snapshot()
		must.NoError(b, err)

		for _, targets := range []int{1, 100, 1000} {
			b.Run(fmt.Sprintf("%s/targets=%d", tc.name, targets), func(b *testing.B) {
				b.ReportAllocs()
				feasible := 0
				for b.Loop() {
					check, err := NewPlacementSim(hclog.NewNullLogger(), snap).Allocation(alloc)
					must.NoError(b, err)
					feasible = 0
					for _, node := range nodes[len(nodes)-targets:] {
						if check.On(node).Feasible {
							feasible++
						}
					}
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*targets), "ns/target")
				must.Positive(b, feasible)
			})
		}
	}
}

// BenchmarkPlacementSim_Group measures the same for one more allocation of a
// group that has ten, against 1 and 1000 targets.
func BenchmarkPlacementSim_Group(b *testing.B) {
	h, nodes := simBenchCluster(b)
	for _, tc := range simBenchCases {
		job := affinityJob("waiting", simBenchPerJob+1)
		tc.setup(job)
		upsertRunning(b, h, job, 100, nodes[:simBenchPerJob]...)
		snap, err := h.State.Snapshot()
		must.NoError(b, err)

		for _, targets := range []int{1, 1000} {
			b.Run(fmt.Sprintf("%s/targets=%d", tc.name, targets), func(b *testing.B) {
				b.ReportAllocs()
				feasible := 0
				for b.Loop() {
					check, err := NewPlacementSim(hclog.NewNullLogger(), snap).Group(job.Namespace, job.ID, "web")
					must.NoError(b, err)
					feasible = 0
					for _, node := range nodes[len(nodes)-targets:] {
						if check.On(node).Feasible {
							feasible++
						}
					}
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*targets), "ns/target")
				must.Positive(b, feasible)
			})
		}
	}
}

// BenchmarkPlacementSim_GroupLargeJob measures one check for a group that has
// 1000 allocations and misses one, by what the current version changed.
func BenchmarkPlacementSim_GroupLargeJob(b *testing.B) {
	cases := []struct {
		name string

		// change makes the current version, nil for that of the allocations.
		change func(*structs.Job)
		held   bool
	}{
		{name: "current"},
		{
			name:   "destructive",
			change: func(job *structs.Job) { job.TaskGroups[0].Tasks[0].Resources.MemoryMB = 300 },
		},
		{
			name:   "in place",
			change: func(job *structs.Job) { job.Priority = 60 },
		},
		{
			name: "in place, waiting for approval",
			change: func(job *structs.Job) {
				job.Priority = 60
				job.Gated = true
			},
			held: true,
		},
	}
	h, nodes := simBenchCluster(b)
	target := simNode("r1")
	simUpsertNodes(b, h, target)
	for _, tc := range cases {
		job := affinityJob("large", len(nodes)+1)
		upsertRunning(b, h, job, 100, nodes...)
		if tc.change != nil {
			job = job.Copy()
			tc.change(job)
			job = simUpsertJob(b, h, job)
		}
		snap, err := h.State.Snapshot()
		must.NoError(b, err)

		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				check, err := NewPlacementSim(hclog.NewNullLogger(), snap).Group(job.Namespace, job.ID, "web")
				if tc.held {
					must.ErrorIs(b, err, ErrNotCurrentVersion)
					continue
				}
				must.NoError(b, err)
				must.True(b, check.On(target).Feasible)
			}
		})
	}
}
