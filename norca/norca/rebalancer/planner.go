// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// fragEpsilon absorbs the rounding of the float division, so that an
// unchanged fragmentation never counts as grown and an improvement equal to
// min_improvement is enough.
const fragEpsilon = 1e-9

// reasonNoAlloc is the skip of a node without an allocation that moves.
const reasonNoAlloc = "no allocation to move"

// Frag is the fragmentation of the free capacity of a set of nodes, per
// dimension: the share of the free capacity that is not on the node with
// the most. 0 means all free capacity is on one node.
type Frag struct{ CPU, Memory float64 }

// Max returns the larger of the two dimensions: the F of the gauge and the
// threshold.
func (f Frag) Max() float64 { return max(f.CPU, f.Memory) }

// Fragmentation measures the free capacity of nodes: per dimension
// 1 - max_i free / sum_i free, and 0 when the sum is 0. The free capacity of
// a node is Capacity - Used, floored at 0. The sums are integers, so the
// order of nodes does not change the result.
func Fragmentation(nodes []*Node) Frag {
	var maxCPU, sumCPU, maxMem, sumMem int64
	for _, n := range nodes {
		cpu := max(n.Capacity.CPU-n.Used.CPU, 0)
		mem := max(n.Capacity.MemoryMB-n.Used.MemoryMB, 0)
		maxCPU, sumCPU = max(maxCPU, cpu), sumCPU+cpu
		maxMem, sumMem = max(maxMem, mem), sumMem+mem
	}
	return Frag{CPU: spread(maxCPU, sumCPU), Memory: spread(maxMem, sumMem)}
}

func spread(most, sum int64) float64 {
	if sum <= 0 {
		return 0
	}
	return 1 - float64(most)/float64(sum)
}

// Improvement returns the larger drop of the two dimensions from before to
// after. It is negative when both grow.
func Improvement(before, after Frag) float64 {
	return max(before.CPU-after.CPU, before.Memory-after.Memory)
}

// Fitter decides whether an allocation fits a target node. target is the
// planner's working copy: its Used holds the moves planned so far.
type Fitter interface {
	Fits(a *Alloc, target *Node) bool
}

// ResourceFit fits an allocation by CPU and memory: in both dimensions
// Used + a must stay at most MaxTargetUtilization of the capacity.
type ResourceFit struct{ MaxTargetUtilization float64 }

// Fits implements Fitter.
func (f ResourceFit) Fits(a *Alloc, target *Node) bool {
	return float64(target.Used.CPU+a.Resources.CPU) <= f.MaxTargetUtilization*float64(target.Capacity.CPU) &&
		float64(target.Used.MemoryMB+a.Resources.MemoryMB) <= f.MaxTargetUtilization*float64(target.Capacity.MemoryMB)
}

// Move is the planned move of an allocation to a node.
type Move struct{ AllocID, TargetNodeID string }

// Plan is the drain of one node of a unit, with the moves it expects.
type Plan struct {
	// NodeID and NodeName name the node to drain.
	NodeID, NodeName string

	// NodePool, Datacenter and Scope are those of the unit; Datacenter is
	// "*" with the region scope.
	NodePool, Datacenter, Scope string

	// Before and After are the fragmentation of the unit now and after the
	// drain.
	Before, After Frag

	// Improvement is Improvement(Before, After).
	Improvement float64

	// Utilization is the utilization of the node.
	Utilization float64

	// Moves are the expected moves, in the order they were placed.
	Moves []Move

	// Hints maps an allocation ID to the datacenter the drainer holds its
	// replacement in. The planner expects it; the controller writes none.
	Hints map[string]string
}

// Skip is a unit or a node the planner made no plan for, and why. NodeID is
// "" for a skip of the whole unit.
//
// Kind is the stable part of the reason: the numbers of Reason change at every
// pass, the kind does not. NodeName is the name of the node, "" for a skip of
// the whole unit.
type Skip struct {
	NodePool, Datacenter, NodeID, NodeName string
	Kind                                   SkipKind
	Reason                                 string
}

// Planner chooses the node of a unit it is worth emptying. It reads only
// its arguments, so the same unit always gives the same plan.
type Planner struct {
	Config *Config

	// Fit decides where an allocation fits. Nil means
	// ResourceFit{Config.MaxTargetUtilization}.
	Fit Fitter
}

// Plan returns the drain of the first candidate of u that is accepted, or
// nil, and the skips: the unit below the threshold, then the nodes that are
// no candidate by node ID, then the refused candidates in their order.
func (p *Planner) Plan(u *Unit) (*Plan, []Skip) {
	skip := func(n *Node, kind SkipKind, reason string) Skip {
		s := Skip{NodePool: u.Pool, Datacenter: u.Datacenter, Kind: kind, Reason: reason}
		if n != nil {
			s.NodeID, s.NodeName = n.ID, n.Name
		}
		return s
	}

	if f := Fragmentation(u.Nodes).Max(); f < p.Config.FragmentationThreshold {
		return nil, []Skip{skip(nil, KindBelowThreshold, fmt.Sprintf("fragmentation %.3f below threshold %.3f", f, p.Config.FragmentationThreshold))}
	}

	nodes := slices.Clone(u.Nodes)
	slices.SortFunc(nodes, func(a, b *Node) int { return strings.Compare(a.ID, b.ID) })

	type candidate struct {
		node        *Node
		utilization float64
	}
	var candidates []candidate
	var skips []Skip
	for _, n := range nodes {
		if kind, reason := p.candidacy(n); kind != "" {
			skips = append(skips, skip(n, kind, reason))
			continue
		}
		candidates = append(candidates, candidate{node: n, utilization: utilization(n)})
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(a.utilization, b.utilization), strings.Compare(a.node.ID, b.node.ID))
	})

	for _, c := range candidates {
		plan, refusal := p.Evaluate(u, c.node)
		if !refusal.Refused() {
			return plan, skips
		}
		skips = append(skips, skip(c.node, refusal.Kind, refusal.Reason))
	}
	return nil, skips
}

// candidacy returns the kind and the text of why n is no candidate, an empty
// kind for a candidate.
func (p *Planner) candidacy(n *Node) (SkipKind, string) {
	if n.NotCandidate != "" {
		return notCandidateRefusal(n)
	}
	if used := utilization(n); used > p.Config.MaxCandidateUtilization {
		return KindUtilization, fmt.Sprintf("utilization %.2f above max_candidate_utilization %.2f", used, p.Config.MaxCandidateUtilization)
	}
	if !slices.ContainsFunc(n.Allocs, func(a *Alloc) bool { return !a.Stays }) {
		return KindNoAllocation, reasonNoAlloc
	}
	return "", ""
}

// notCandidatePrefix starts the text of a node that is no candidate.
const notCandidatePrefix = "not a candidate: "

// notCandidateRefusal returns the kind and the text of a node whose
// NotCandidate is set, the skip of a pass and the refusal of a move. The
// text decides; a node without a kind must not become drainable, so
// KindProtected is the fallback: the node is withheld from drains.
func notCandidateRefusal(n *Node) (SkipKind, string) {
	return cmp.Or(n.NotCandidateKind, KindProtected), notCandidatePrefix + n.NotCandidate
}

// Evaluate simulates the drain of candidate, a node of u (see Simulate), and
// accepts or refuses it. It checks neither the threshold of the unit nor the
// candidacy of the node: its caller does, as Plan does, and a manual move runs
// the candidacy checks of a pass too. A refusal of the acceptance
// (KindWouldGrow, then KindLowImprovement) comes with the simulated plan, for
// its numbers; the refusals of Simulate with nil.
func (p *Planner) Evaluate(u *Unit, candidate *Node) (*Plan, Refusal) {
	plan, refusal := p.Simulate(u, candidate)
	if refusal.Refused() {
		return nil, refusal
	}
	if plan.After.CPU > plan.Before.CPU+fragEpsilon || plan.After.Memory > plan.Before.Memory+fragEpsilon {
		return plan, Refusal{KindWouldGrow, "fragmentation would grow"}
	}
	if p.Config.AfterDrain != AfterDrainIneligible && plan.Improvement+fragEpsilon < p.Config.MinImprovement {
		return plan, Refusal{KindLowImprovement, fmt.Sprintf("expected improvement %.3f below min_improvement %.3f", plan.Improvement, p.Config.MinImprovement)}
	}
	return plan, Refusal{}
}

// Simulate simulates the drain of candidate, a node of u: where each
// allocation that moves fits, the hints, and the fragmentation before and
// after. It never refuses on the acceptance: a plan that would grow the
// fragmentation or improve it too little is returned without a refusal. It
// refuses a node that is not one of u (KindNotInUnit), a node without an
// allocation that moves (KindNoAllocation) and an allocation that fits no
// other node (KindNoFit), with a nil plan.
func (p *Planner) Simulate(u *Unit, candidate *Node) (*Plan, Refusal) {
	if !slices.ContainsFunc(u.Nodes, func(n *Node) bool { return n.ID == candidate.ID }) {
		return nil, Refusal{KindNotInUnit, fmt.Sprintf("node %s is not a node of the unit %s/%s", candidate.ID, u.Pool, u.Datacenter)}
	}
	var moving, stays []*Alloc
	for _, a := range candidate.Allocs {
		if a.Stays {
			stays = append(stays, a)
		} else {
			moving = append(moving, a)
		}
	}
	if len(moving) == 0 {
		return nil, Refusal{KindNoAllocation, reasonNoAlloc}
	}
	slices.SortFunc(moving, func(a, b *Alloc) int {
		return cmp.Or(
			cmp.Compare(b.Resources.MemoryMB, a.Resources.MemoryMB),
			cmp.Compare(b.Resources.CPU, a.Resources.CPU),
			strings.Compare(a.ID, b.ID),
		)
	})

	// The working copies of the other nodes, by node ID.
	targets := make([]*Node, 0, len(u.Nodes))
	for _, n := range u.Nodes {
		if n.ID != candidate.ID {
			c := *n
			targets = append(targets, &c)
		}
	}
	slices.SortFunc(targets, func(a, b *Node) int { return strings.Compare(a.ID, b.ID) })

	fit := p.Fit
	if fit == nil {
		fit = ResourceFit{MaxTargetUtilization: p.Config.MaxTargetUtilization}
	}

	plan := &Plan{
		NodeID:      candidate.ID,
		NodeName:    candidate.Name,
		NodePool:    u.Pool,
		Datacenter:  u.Datacenter,
		Scope:       u.Scope,
		Utilization: utilization(candidate),
		Hints:       map[string]string{},
	}
	rest := *candidate
	rest.Allocs = stays
	for _, a := range moving {
		target := bestFit(u.Scope, candidate, a, targets, fit)
		if target == nil {
			return nil, Refusal{KindNoFit, fmt.Sprintf("allocation %s fits no other node", a.ID)}
		}
		target.Used.CPU += a.Resources.CPU
		target.Used.MemoryMB += a.Resources.MemoryMB
		rest.Used.CPU -= a.Resources.CPU
		rest.Used.MemoryMB -= a.Resources.MemoryMB

		plan.Moves = append(plan.Moves, Move{AllocID: a.ID, TargetNodeID: target.ID})
		if structs.RebalanceHintApplies(u.Scope, a.Narrow) {
			plan.Hints[a.ID] = candidate.Datacenter
		}
	}

	// The expected state: an eligible node stays in the unit with its
	// staying allocations, an ineligible one leaves it.
	expected := targets
	if p.Config.AfterDrain != AfterDrainIneligible {
		expected = append(expected, &rest)
	}
	plan.Before = Fragmentation(u.Nodes)
	plan.After = Fragmentation(expected)
	plan.Improvement = Improvement(plan.Before, plan.After)
	return plan, Refusal{}
}

// bestFit returns the target a takes: of the targets the scope allows and
// fit accepts, the one with the least memory left after the move, then the
// least CPU left, then the lowest node ID. targets are sorted by node ID.
func bestFit(scope string, candidate *Node, a *Alloc, targets []*Node, fit Fitter) *Node {
	var best *Node
	var bestMem, bestCPU int64
	for _, t := range targets {
		if !allowedTarget(scope, candidate, a, t) || !fit.Fits(a, t) {
			continue
		}
		mem := t.Capacity.MemoryMB - t.Used.MemoryMB - a.Resources.MemoryMB
		cpu := t.Capacity.CPU - t.Used.CPU - a.Resources.CPU
		if best == nil || mem < bestMem || (mem == bestMem && cpu < bestCPU) {
			best, bestMem, bestCPU = t, mem, cpu
		}
	}
	return best
}

// allowedTarget returns whether the scope lets a move from candidate to t.
// With the region scope t must be in a datacenter of the job, and in the
// datacenter of candidate when the group narrows the scope.
func allowedTarget(scope string, candidate *Node, a *Alloc, t *Node) bool {
	if scope != ScopeRegion {
		return true
	}
	if !inAnyDC(t, a.Datacenters) {
		return false
	}
	return !a.Narrow || t.Datacenter == candidate.Datacenter
}

// inAnyDC applies structs.Node.IsInAnyDC to the node of the state, or to
// the datacenter of n when the snapshot left Raw nil.
func inAnyDC(n *Node, datacenters []string) bool {
	raw := n.Raw
	if raw == nil {
		raw = &structs.Node{Datacenter: n.Datacenter}
	}
	return raw.IsInAnyDC(datacenters)
}

// utilization returns the larger of the CPU and memory shares of n.
func utilization(n *Node) float64 {
	return max(share(n.Used.CPU, n.Capacity.CPU), share(n.Used.MemoryMB, n.Capacity.MemoryMB))
}

// share returns used / capacity; a dimension without capacity is full when
// anything uses it and empty otherwise.
func share(used, capacity int64) float64 {
	if capacity <= 0 {
		if used > 0 {
			return 1
		}
		return 0
	}
	return float64(used) / float64(capacity)
}
