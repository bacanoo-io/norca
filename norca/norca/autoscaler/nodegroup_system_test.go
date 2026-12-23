// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The nodes have 8000 MB, and the work asks for 6000. A system job of 3000 MB leaves too
// little on a new node when it is sure to run there.
func TestSystemWork(t *testing.T) {
	ci.Parallel(t)
	constraint := func(target, value string) func(*structs.Job) {
		return func(job *structs.Job) {
			job.Constraints = []*structs.Constraint{{LTarget: target, RTarget: value, Operand: "="}}
		}
	}
	for _, tc := range []struct {
		name  string
		nodes int
		setup func(*structs.Job)
		want  int64 // the scale: 1, or 2 with a node for the work
	}{
		{name: "it runs on each node", nodes: 1, want: 1},
		{name: "no node is there yet", want: 1},
		{name: "another datacenter", nodes: 1, want: 2, setup: func(job *structs.Job) { job.Datacenters = []string{"dc-b"} }},
		{name: "a pattern of datacenters", nodes: 1, want: 1, setup: func(job *structs.Job) { job.Datacenters = []string{"dc-*"} }},
		{name: "any pool", nodes: 1, want: 1, setup: func(job *structs.Job) { job.NodePool = structs.NodePoolAll }},
		{name: "another pool", nodes: 1, want: 2, setup: func(job *structs.Job) { job.NodePool = structs.NodePoolDefault }},
		{name: "another class", nodes: 1, want: 2, setup: constraint("${node.class}", "big")},
		{name: "another class, no node", want: 2, setup: constraint("${node.class}", "big")},
		{name: "an attribute that the nodes have", nodes: 1, want: 1, setup: constraint("${attr.kernel.name}", "linux")},
		{name: "an attribute that they have not", nodes: 1, want: 2, setup: constraint("${attr.kernel.name}", "darwin")},
		{name: "an attribute that is not known without a node", want: 2, setup: constraint("${attr.kernel.name}", "linux")},
		{name: "one node by its name", nodes: 1, want: 2, setup: constraint("${node.unique.name}", "n0")},
		{name: "a driver they have not", nodes: 1, want: 2, setup: func(job *structs.Job) { job.TaskGroups[0].Tasks[0].Driver = "qemu" }},
		{name: "stopped", nodes: 1, want: 2, setup: func(job *structs.Job) { job.Stop = true }},
		{name: "no count", nodes: 1, want: 2, setup: func(job *structs.Job) { job.TaskGroups[0].Count = 0 }},
		{name: "sysbatch", nodes: 1, want: 2, setup: func(job *structs.Job) { job.Type = structs.JobTypeSysBatch }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, objects, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, bigWork(1, "dc-a"))
			c := newMoveCluster(t, h, tc.nodes)
			c.run("agent", 3000, func(job *structs.Job) {
				job.Type, job.TaskGroups[0].Count = structs.JobTypeSystem, 1
				if tc.setup != nil {
					tc.setup(job)
				}
			})
			must.Eq(t, tc.want, (&raisedCluster{t: t, h: h, objects: objects}).looks(1))
		})
	}
}
