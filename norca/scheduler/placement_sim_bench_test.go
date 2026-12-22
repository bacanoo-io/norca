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

// BenchmarkPlacementSim measures the checks of one allocation against 1, 100
// and 1000 targets, in a cluster of 1000 nodes in 20 racks with 5000
// allocations of 500 jobs. One operation is the preparation of the allocation
// and one check per target; ns/target is its time by target.
func BenchmarkPlacementSim(b *testing.B) {
	const (
		numNodes = 1000
		numRacks = 20
		numJobs  = 500
		perJob   = 10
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

	cases := []struct {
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
	for _, tc := range cases {
		job := affinityJob("moving", perJob)
		tc.setup(job)
		alloc := upsertRunning(b, h, job, 100, nodes[:perJob]...)[0]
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
					for _, node := range nodes[numNodes-targets:] {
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
