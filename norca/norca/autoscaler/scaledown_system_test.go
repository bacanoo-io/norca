// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// System jobs run on every node, so their use alone holds none. The nodes have 8192 MB,
// and the agent takes 3000 of each.
func TestScaleDown_OnlySystemJobs(t *testing.T) {
	ci.Parallel(t)
	system := func(job *structs.Job) { job.Type, job.TaskGroups[0].Count = structs.JobTypeSystem, 1 }
	sysbatch := func(job *structs.Job) { job.Type, job.TaskGroups[0].Count = structs.JobTypeSysBatch, 1 }
	for _, tc := range []struct {
		name     string
		nodes    int
		reported int // by the operator, when it is not nodes
		spec     map[string]any
		block    map[string]any
		setup    func(*moveCluster)
		want     int64
	}{
		{name: "one node", nodes: 1, want: 1},
		{name: "two nodes", nodes: 2, want: 1},
		{name: "the minimum", nodes: 2, want: 2, spec: map[string]any{"min": float64(2)}},
		{name: "the headroom in nodes", nodes: 2, want: 2, spec: map[string]any{"headroom_nodes": float64(1)}},
		{name: "the headroom in percent", nodes: 2, want: 1, spec: map[string]any{"headroom_percent": float64(20)}},
		{name: "a node that the servers do not know", nodes: 1, reported: 2, want: 2},
		{name: "a service on one of them", nodes: 2, want: 2, setup: func(c *moveCluster) { c.run("web", 100, nil, 1) }},
		{name: "a sysbatch job, its node is drained", nodes: 2, want: 1, setup: func(c *moveCluster) { c.run("scan", 100, sysbatch, 0, 1) }},
		{name: "a sysbatch job, no node is drained", nodes: 2, want: 2, block: map[string]any{"selector": selectorEmpty},
			setup: func(c *moveCluster) { c.run("scan", 100, sysbatch, 0) }},
		{name: "a share that is never reached", nodes: 2, want: 2, block: map[string]any{"utilization_below": float64(0)}},
		{name: "a system job, no node is drained", nodes: 2, want: 1, block: map[string]any{"selector": selectorEmpty}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reported := max(tc.reported, tc.nodes)
			g := downGroup("workers-a", "dc-a", tc.block)
			g.spec["min"], g.spec["replicas"], g.status["replicas"] = float64(1), float64(reported), float64(reported)
			for key, value := range tc.spec {
				g.spec[key] = value
			}
			h, objects, _ := demandHarness(t, []testGroup{g}, nil)
			gauges(h, float64(reported), 45)
			c := newMoveCluster(t, h, tc.nodes)
			on := make([]int, tc.nodes)
			for i := range on {
				on[i] = i
			}
			c.run("agent", 3000, system, on...)
			if tc.setup != nil {
				tc.setup(c)
			}
			must.Eq(t, tc.want, (&raisedCluster{t: t, h: h, objects: objects}).looks(30))
		})
	}
}
