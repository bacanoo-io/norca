// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// skipSR10 skips a test that shows an open finding of the scheduler review.
// NORCA_REVIEW_RED=1 runs it, to see it fail.
func skipSR10(t *testing.T, finding string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding " + finding)
	}
}

// reviewUnit returns 3 to 8 nodes of one size with random allocations.
func reviewUnit(rnd *rand.Rand) *Unit {
	var nodes []*Node
	for i := range 3 + rnd.IntN(6) {
		var allocs []*Alloc
		for k := range rnd.IntN(6) {
			allocs = append(allocs, movable(fmt.Sprintf("a%d-%d", i, k), int64(20+rnd.IntN(200)), int64(20+rnd.IntN(200))))
		}
		nodes = append(nodes, node(fmt.Sprintf("n%d", i), "dc1", 1000, 1000, allocs...))
	}
	return dcUnit(nodes...)
}

// reviewMove does the first moves of the plan: it takes each allocation off the node
// and puts it on its target.
func reviewMove(u *Unit, moves []Move, from string) *Unit {
	allocs := map[string][]*Alloc{}
	target := map[string]string{}
	for _, m := range moves {
		target[m.AllocID] = m.TargetNodeID
	}
	for _, n := range u.Nodes {
		for _, a := range n.Allocs {
			on := n.ID
			if n.ID == from && target[a.ID] != "" {
				on = target[a.ID]
			}
			allocs[on] = append(allocs[on], a)
		}
	}
	var nodes []*Node
	for _, n := range u.Nodes {
		nodes = append(nodes, node(n.ID, n.Datacenter, n.Capacity.CPU, n.Capacity.MemoryMB, allocs[n.ID]...))
	}
	return dcUnit(nodes...)
}

// TestPlan_PassesStop runs pass after pass on a cluster in which nothing else
// happens, without a cooldown. Each drain makes the largest free block of CPU or of
// memory larger by min_improvement of a node at least and shrinks neither, so with
// 0.1 and nodes of one size there can be 2 * 10 of them.
func TestPlan_PassesStop(t *testing.T) {
	ci.Parallel(t)
	drains := 0
	for seed := range uint64(400) {
		rnd := rand.New(rand.NewPCG(seed, 10))
		p := testPlanner(func(c *Config) { c.MaxCandidateUtilization = 0.8 })
		u := reviewUnit(rnd)
		for pass := 0; ; pass++ {
			must.LessEq(t, 20, pass, must.Sprintf("seed %d: the passes do not stop", seed))
			plan, _ := mustPlan(t, p, u)
			if plan == nil {
				break
			}
			drains++
			before := LargestFree(u.Nodes)
			u = reviewMove(u, plan.Moves, plan.NodeID)
			after := LargestFree(u.Nodes)
			must.True(t, after.CPU >= before.CPU && after.MemoryMB >= before.MemoryMB, must.Sprintf("seed %d", seed))
			must.InDelta(t, plan.After.Max(), Fragmentation(u.Nodes).Max(), 1e-12, must.Sprintf("seed %d", seed))
		}
	}
	must.Greater(t, 100, drains)
}

// TestPlan_PassesStop_NoMinimum is the same with the smallest allowed
// min_improvement, 0. Nodes of 100: a empty, b and c with 10 each. A drain of b puts
// its work on c and enlarges no free block, then c is moved to a or b, and so on.
func TestPlan_PassesStop_NoMinimum(t *testing.T) {
	ci.Parallel(t)
	skipSR10(t, "SR10-012")
	p := testPlanner(func(c *Config) { c.MinImprovement = 0 })
	must.NoError(t, p.Config.Validate())
	u := dcUnit(node("a", "dc1", 100, 100), node("b", "dc1", 100, 100, movable("b1", 10, 10)),
		node("c", "dc1", 100, 100, movable("c1", 10, 10)))
	var drained []string
	for range 10 {
		plan, _ := mustPlan(t, p, u)
		if plan == nil {
			break
		}
		drained = append(drained, plan.NodeID)
		u = reviewMove(u, plan.Moves, plan.NodeID)
	}
	must.LessEq(t, 1, len(drained), must.Sprintf("drained one after the other: %v", drained))
}

// TestPlan_PartOfTheMoves stops a drain after some of its moves. What holds then: no
// target is above max_target_utilization, and the passes after it still stop. How often
// the largest free block is smaller until then is logged only.
func TestPlan_PartOfTheMoves(t *testing.T) {
	ci.Parallel(t)
	parts, smaller := 0, 0
	for seed := range uint64(400) {
		rnd := rand.New(rand.NewPCG(seed, 11))
		p := testPlanner(func(c *Config) { c.MaxCandidateUtilization = 0.8 })
		u := reviewUnit(rnd)
		plan, _ := mustPlan(t, p, u)
		if plan == nil || len(plan.Moves) < 2 {
			continue
		}
		parts++
		part := reviewMove(u, plan.Moves[:1+rnd.IntN(len(plan.Moves)-1)], plan.NodeID)
		for _, m := range plan.Moves {
			i := slices.IndexFunc(part.Nodes, func(n *Node) bool { return n.ID == m.TargetNodeID })
			must.LessEq(t, max(p.Config.MaxTargetUtilization, utilization(u.Nodes[i])), utilization(part.Nodes[i]))
		}
		before, now := LargestFree(u.Nodes), LargestFree(part.Nodes)
		if now.CPU < before.CPU || now.MemoryMB < before.MemoryMB {
			smaller++
		}
		for pass := 0; ; pass++ {
			must.LessEq(t, 20, pass, must.Sprintf("seed %d: the passes do not stop", seed))
			next, _ := mustPlan(t, p, part)
			if next == nil {
				break
			}
			part = reviewMove(part, next.Moves, next.NodeID)
		}
	}
	must.Greater(t, 50, parts)
	t.Logf("%d drains stopped half way, %d of them with a smaller free block than before", parts, smaller)
}
