// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// maxElsewhereChecks is how many nodes outside of the unit that is planned a pass
// checks to find out whether blocked work fits without a drain: a tenth of
// maxPassChecks. Ten works that some constraint keeps off every node would
// otherwise use up half the checks of a unit in a region of 5000 nodes.
const maxElsewhereChecks = 20000

// freeRoom answers whether a blocked work fits on a node of the region as the
// nodes are now. Such work gets no drain: it only waits for its evaluation. The
// answer is the same in every unit, so a pass looks for it once for each work.
type freeRoom struct {
	// nodes are the schedulable nodes of the region, those of skipped units too.
	nodes []*Node

	// checks counts the checks of nodes outside of the unit, at most limit.
	checks, limit int

	// found are the answers so far, nil for work that fits on no node.
	found map[*BlockedWork]*Node
}

// newFreeRoom returns the answers of a pass over nodes.
func newFreeRoom(nodes []*Node) *freeRoom {
	return &freeRoom{nodes: nodes, limit: maxElsewhereChecks, found: map[*BlockedWork]*Node{}}
}

// node returns a node where w, the work of the last BeginGroup of sim, fits, nil
// when none is found. The nodes of u are always checked. The others are left out
// once their limit or budget is used up. What is missed then is found by the check
// right before the start of the drain (recheck.workRefusal), which knows no limit.
func (f *freeRoom) node(sim Simulation, budget *Budget, u *Unit, w *BlockedWork) *Node {
	if n, ok := f.found[w]; ok {
		return n
	}
	complete := true
	for _, n := range nodesWithRoom(f.nodes, w) {
		if !u.covers(n) {
			if f.checks >= f.limit || budget.refusal().Refused() {
				complete = false
				continue
			}
			f.checks++
		}
		if sim.On(n).Feasible {
			f.found[w] = n
			return n
		}
	}
	if complete {
		f.found[w] = nil
	}
	return nil
}

// covers returns whether n is one of the nodes u is made of.
func (u *Unit) covers(n *Node) bool {
	return n.Pool == u.Pool && (u.Scope == ScopeRegion || n.Datacenter == u.Datacenter)
}

// nodesWithRoom returns those of nodes that the job of w allows and that have the
// CPU and memory of w free. Most blocked work misses just these, so this spares
// most checks of the scheduler. The first ones have the most room, so that a node
// that fits comes early.
func nodesWithRoom(nodes []*Node, w *BlockedWork) []*Node {
	type roomy struct {
		node *Node
		room float64 // how many times w goes into the scarcer resource
	}
	times := func(free, ask int64) float64 { return float64(free) / float64(max(ask, 1)) }
	var out []roomy
	for _, n := range nodes {
		free := Resources{CPU: n.Capacity.CPU - n.Used.CPU, MemoryMB: n.Capacity.MemoryMB - n.Used.MemoryMB}
		if free.CPU < w.Ask.CPU || free.MemoryMB < w.Ask.MemoryMB || !w.inPool(n.Pool) || !inAnyDC(n, w.Datacenters) {
			continue
		}
		out = append(out, roomy{node: n, room: min(times(free.CPU, w.Ask.CPU), times(free.MemoryMB, w.Ask.MemoryMB))})
	}
	slices.SortFunc(out, func(a, b roomy) int {
		return cmp.Or(cmp.Compare(b.room, a.room), strings.Compare(a.node.ID, b.node.ID))
	})
	sorted := make([]*Node, 0, len(out))
	for _, r := range out {
		sorted = append(sorted, r.node)
	}
	return sorted
}

// leastAsk returns what an allocation of tg takes of a node at least: the CPU and
// memory of the tasks that run together all the time. What the tasks with a
// lifecycle need more, and CPU in cores, is not in it, so the scheduler may refuse
// a node with this much free, but never takes one with less.
func leastAsk(tg *structs.TaskGroup) Resources {
	var r Resources
	for _, task := range tg.Tasks {
		if task.Lifecycle != nil || task.Resources == nil {
			continue
		}
		r.MemoryMB += int64(task.Resources.MemoryMB)
		if task.Resources.Cores == 0 {
			r.CPU += int64(task.Resources.CPU)
		}
	}
	return r
}

// fitsNowRefusal returns the refusal of a drain for work, the one of the last
// BeginGroup of sim, when it fits on one of nodes as they are now. The check of
// the scheduler leaves out the nodes that are not schedulable and those the job
// does not allow. It has no limit: with 5000 nodes it takes about 0.2 s. It returns
// the error of the context when that ends before.
func fitsNowRefusal(ctx context.Context, sim Simulation, nodes []*structs.Node, work *BlockedWork) (Refusal, error) {
	for _, n := range nodes {
		if err := ctx.Err(); err != nil {
			return Refusal{}, err
		}
		if sim.On(&Node{ID: n.ID, Name: n.Name, Datacenter: n.Datacenter, Pool: n.NodePool, Raw: n}).Feasible {
			return Refusal{KindStartChanged, fmt.Sprintf("not started: %s fits on node %s without a drain", work.name(), n.Name)}, nil
		}
	}
	return Refusal{}, nil
}
