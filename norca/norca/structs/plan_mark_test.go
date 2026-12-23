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
func TestPlan_MarkNode(t *testing.T) {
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
		rewind := p.MarkNode(node)
		p.AppendStoppedAlloc(alloc("d", node), "", "", "")
		p.AppendPreemptedAlloc(alloc("e", node), "f")
		p.AppendAlloc(alloc("f", node), nil)
		must.Eq(t, 1, p.NumPreempted(NewNamespacedID("job-e", DefaultNamespace), "web"))
		rewind()
		must.Eq(t, ids(build().NodeUpdate), ids(p.NodeUpdate))
		must.Eq(t, ids(build().NodeAllocation), ids(p.NodeAllocation))
		must.Eq(t, ids(build().NodePreemptions), ids(p.NodePreemptions))
		must.Eq(t, build().Steps, p.Steps)
		must.Eq(t, 0, p.NumPreempted(NewNamespacedID("job-e", DefaultNamespace), "web"))
		must.Eq(t, 1, p.NumPreempted(NewNamespacedID("job-b", DefaultNamespace), "web"))
	}
}

// What is added to a plan or withdrawn from it does not change its fork, nor the other way.
func TestPlan_Fork(t *testing.T) {
	ci.Parallel(t)
	alloc := func(id string) *Allocation {
		return &Allocation{ID: id, NodeID: "node", JobID: "job-" + id, Namespace: DefaultNamespace, TaskGroup: "web", Job: &Job{}}
	}
	ids := func(allocs []*Allocation) (out []string) {
		for _, a := range allocs {
			out = append(out, a.ID)
		}
		return out
	}
	p := &Plan{Job: &Job{}, NodeUpdate: map[string][]*Allocation{}, NodeAllocation: map[string][]*Allocation{},
		NodePreemptions: map[string][]*Allocation{}}
	for _, id := range []string{"a", "b", "c"} { // the slice has room for a fourth
		p.AppendStoppedAlloc(alloc(id), "gone", "", "")
	}
	p.AppendPreemptedAlloc(alloc("d"), "e")
	p.AppendAlloc(alloc("e"), nil)

	fork := p.Fork()
	must.Eq(t, p.Job, fork.Job)
	p.AppendStoppedAlloc(alloc("p"), "gone", "", "")
	fork.AppendStoppedAlloc(alloc("f"), "gone", "", "")
	fork.WithdrawStoppedAlloc(alloc("a"), "gone")
	fork.AppendPreemptedAlloc(alloc("g"), "f")
	fork.AppendAlloc(alloc("h"), nil)

	must.Eq(t, []string{"a", "b", "c", "p"}, ids(p.NodeUpdate["node"]))
	must.Eq(t, []string{"b", "c", "f"}, ids(fork.NodeUpdate["node"]))
	must.Eq(t, []string{"d"}, ids(p.NodePreemptions["node"]))
	must.Eq(t, []string{"d", "g"}, ids(fork.NodePreemptions["node"]))
	must.Eq(t, []string{"e"}, ids(p.NodeAllocation["node"]))
	must.Eq(t, []string{"e", "h"}, ids(fork.NodeAllocation["node"]))
	must.Eq(t, 0, p.NumPreempted(NewNamespacedID("job-g", DefaultNamespace), "web"))
	must.Eq(t, 1, fork.NumPreempted(NewNamespacedID("job-d", DefaultNamespace), "web"))
}
