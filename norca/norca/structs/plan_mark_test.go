// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// A plan is as before after what was added for a node is taken back, also when the node, or
// another one, had something in the plan already.
func TestPlan_Rewind(t *testing.T) {
	ci.Parallel(t)
	alloc := func(id, node string) *Allocation {
		return &Allocation{ID: id, NodeID: node, JobID: "job-" + id, Namespace: DefaultNamespace, TaskGroup: "web", Job: &Job{}}
	}
	ids := func(byNode map[string][]*Allocation) map[string][]string {
		out := map[string][]string{}
		for node, allocs := range byNode {
			for _, a := range allocs {
				out[node] = append(out[node], a.ID)
			}
		}
		return out
	}
	for _, node := range []string{"used", "new"} {
		build := func() *Plan {
			p := &Plan{Job: &Job{}, NodeUpdate: map[string][]*Allocation{}, NodeAllocation: map[string][]*Allocation{},
				NodePreemptions: map[string][]*Allocation{}}
			p.AppendStoppedAlloc(alloc("a", "used"), "", "", "")
			p.AppendPreemptedAlloc(alloc("b", "used"), "c")
			p.AppendAlloc(alloc("c", "used"), nil)
			return p
		}
		p := build()
		mark := p.MarkNode(node)
		p.AppendStoppedAlloc(alloc("d", node), "", "", "")
		p.AppendPreemptedAlloc(alloc("e", node), "f")
		p.AppendAlloc(alloc("f", node), nil)
		must.Eq(t, 1, p.NumPreempted(NewNamespacedID("job-e", DefaultNamespace), "web"))
		p.Rewind(mark)
		must.Eq(t, ids(build().NodeUpdate), ids(p.NodeUpdate))
		must.Eq(t, ids(build().NodeAllocation), ids(p.NodeAllocation))
		must.Eq(t, ids(build().NodePreemptions), ids(p.NodePreemptions))
		must.Eq(t, build().Steps, p.Steps)
		must.Eq(t, 0, p.NumPreempted(NewNamespacedID("job-e", DefaultNamespace), "web"))
		must.Eq(t, 1, p.NumPreempted(NewNamespacedID("job-b", DefaultNamespace), "web"))
	}
}
