// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// improvementEpsilon absorbs the rounding of the float division, so that an
// improvement equal to min_improvement is enough.
const improvementEpsilon = 1e-9

// scoreEpsilon is the largest difference of two scores that count as equal.
const scoreEpsilon = 1e-9

// maxNoFitReasons is how many reasons the refusal of an allocation that fits
// no other node names.
const maxNoFitReasons = 3

// The skips and reasons of the planner with a fixed text.
const (
	// reasonNoAlloc is the skip of a node without an allocation that moves.
	reasonNoAlloc = "no allocation to move"

	// reasonTargetUtilization counts the targets over
	// max_target_utilization in the refusal of an allocation.
	reasonTargetUtilization = "max_target_utilization"
)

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

// LargestFree returns, per dimension, the largest free capacity of one node.
// The two may be on different nodes. A node with more used than it has counts
// as full.
func LargestFree(nodes []*Node) Resources {
	var largest Resources
	for _, n := range nodes {
		largest.CPU = max(largest.CPU, n.Capacity.CPU-n.Used.CPU)
		largest.MemoryMB = max(largest.MemoryMB, n.Capacity.MemoryMB-n.Used.MemoryMB)
	}
	return largest
}

// Growth returns by how much the largest free block of a unit grows when n is
// emptied of what moves, as a share of the capacity of n: the larger of the two
// dimensions, 0 when neither grows or n has no capacity. largest is the
// LargestFree of the unit now.
//
// It needs no simulation: all that moves leaves n, and the other nodes only
// fill up. It is a share of n, not of the unit, so it does not depend on how
// many nodes the unit has: the drop of the fragmentation does, and is next to
// nothing in a large one. For equal nodes it is the utilization of the least
// used node.
func Growth(largest Resources, n *Node) float64 {
	stays := n.staying()
	return max(0,
		blockGrowth(largest.CPU, n.Capacity.CPU-stays.CPU, n.Capacity.CPU),
		blockGrowth(largest.MemoryMB, n.Capacity.MemoryMB-stays.MemoryMB, n.Capacity.MemoryMB))
}

// blockGrowth returns how much larger free is than largest, as a share of
// capacity; it is negative when free is smaller, and 0 without capacity.
func blockGrowth(largest, free, capacity int64) float64 {
	if capacity <= 0 {
		return 0
	}
	return float64(free-largest) / float64(capacity)
}

// Simulation places the allocations of one drain, one after the other.
type Simulation interface {
	// Begin starts the checks of a, on top of the placements so far. It
	// returns scheduler.ErrNoPlacement or scheduler.ErrNotCurrentVersion
	// for an allocation the scheduler would not replace as simulated.
	Begin(a *Alloc) error

	// Current is the placement of the allocation of Begin where it runs
	// now: the better one, by Preference, of the one with the placements so
	// far and the one without them. It is valid until Place.
	Current() (scheduler.Placement, error)

	// On checks the allocation of Begin on target.
	On(target *Node) scheduler.Placement

	// Place moves the allocation of Begin to the node of p, a feasible
	// answer of On.
	Place(p scheduler.Placement)

	// BeginGroup starts the checks of one more allocation of the group of w,
	// the one the scheduler would try first, on top of the placements so far.
	// On answers for it then. It returns scheduler.ErrNoPlacement or
	// scheduler.ErrNotCurrentVersion when the scheduler has nothing to place
	// for the group.
	BeginGroup(w *BlockedWork) error

	// Vacate takes the allocations off their node without a target. The group
	// of BeginGroup must not have one of them.
	Vacate(allocs ...*Alloc)

	// Clone returns a simulation with the placements so far. What is placed in
	// one of the two later the other does not see. It has no checks started.
	Clone() Simulation
}

// countedSimulation counts the checks of a simulation on budget, each Begin and
// Current as beginChecks, and BeginGroup as groupChecks. A Clone counts nothing.
type countedSimulation struct {
	Simulation
	budget *Budget
}

// Begin implements Simulation.
func (s *countedSimulation) Begin(a *Alloc) error {
	s.budget.spend(beginChecks)
	return s.Simulation.Begin(a)
}

// BeginGroup implements Simulation.
func (s *countedSimulation) BeginGroup(w *BlockedWork) error {
	s.budget.spend(groupChecks(w))
	return s.Simulation.BeginGroup(w)
}

// Current implements Simulation.
func (s *countedSimulation) Current() (scheduler.Placement, error) {
	s.budget.spend(beginChecks)
	return s.Simulation.Current()
}

// On implements Simulation.
func (s *countedSimulation) On(target *Node) scheduler.Placement {
	s.budget.spend(1)
	return s.Simulation.On(target)
}

// Move is the planned move of an allocation to a node.
type Move struct {
	AllocID, TargetNodeID string

	// Scored is whether the scores are set. They are not when the node the
	// allocation runs on is not feasible for it today, and without the
	// scheduler checks.
	Scored bool

	// ScoreBefore and ScoreAfter are the scheduler.Placement.Preference of the
	// allocation where it runs now and on the target. ScoreAfter is the one
	// with the moves of the plan before this one, ScoreBefore the higher one of
	// with and without them: a partner that moved first is a loss too.
	ScoreBefore, ScoreAfter float64
}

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

	// Improvement is the Growth of the largest free block of the unit by the
	// drain, 0 with after_drain = "ineligible": the emptied node leaves the
	// unit, and no block of the others grows.
	Improvement float64

	// Utilization is the utilization of the node.
	Utilization float64

	// Moves are the expected moves, in the order they were placed.
	Moves []Move

	// ScoreChange is the sum of ScoreAfter - ScoreBefore over the scored moves.
	ScoreChange float64

	// MaxScoreLoss is the largest ScoreBefore - ScoreAfter of one move, 0 for
	// none. The limit of it is Config.MaxScoreLoss.
	MaxScoreLoss float64

	// Hints maps an allocation ID to the datacenter the drainer holds its
	// replacement in. The planner expects it; the controller writes none.
	Hints map[string]string

	// Work is the blocked work the drained node has room for, one of
	// Planner.Blocked; nil with TriggerFragmentation and for a manual move.
	Work *BlockedWork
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

	// Simulated is set for a candidate the scheduler checks refused, not
	// the checks before them. The controller gives such a node the last
	// turn at the next pass when this one reached its limit.
	Simulated bool
}

// Planner chooses the node of a unit it is worth emptying. It reads only its
// fields and arguments, so the same unit with the same Budget and Last always
// gives the same plan.
type Planner struct {
	Config *Config

	// Blocked is View.Blocked, the work a drain is started for with
	// TriggerBlocked.
	Blocked []*BlockedWork

	// AfterWork chooses the works of Blocked that are checked, when a unit has
	// more than maxUnitWork: see unitWork. Nil starts with the first ones.
	AfterWork *BlockedWork

	// Rooms are the rooms of the held works of Blocked. The simulations of
	// NewSimulation have these works on their nodes already.
	Rooms []*promisedRoom

	// Free tells which of Blocked fits without a drain, on any node of the region.
	// Nil looks at the nodes of the unit only.
	Free *freeRoom

	// NewSimulation starts a simulation on the state of the unit. Nil checks CPU
	// and memory only, and then nothing is drained with TriggerBlocked.
	NewSimulation func() Simulation

	// Budget are the scheduler checks Plan may use, shared by the units of a
	// pass: Plan counts its own on it. Nil is a budget with the default limits
	// for every call. Evaluate and Simulate have no limit and count nothing.
	Budget *Budget

	// Last are the nodes Plan tries after the others: those that had their turn
	// in an earlier pass.
	Last map[string]bool

	// HoldLast makes Plan leave the nodes of Last to a later pass once it
	// checked another candidate, so that they do not use the budget before the
	// units after this one had their turn.
	HoldLast bool
}

// newSimulation returns the simulation of one drain, nil without one.
func (p *Planner) newSimulation() Simulation {
	if p.NewSimulation == nil {
		return nil
	}
	return p.NewSimulation()
}

// unitPlan is what Planner.search found in a unit.
type unitPlan struct {
	// plan is the drain, nil for none.
	plan *Plan

	skips []Skip

	// passed are the IDs of the candidates that had their checks and are neither
	// planned nor refused: they make no room for work that comes before, or as
	// early as, that of the plan. Only with TriggerBlocked.
	passed []string

	// beatable is whether another candidate could still beat the plan, because it
	// is not for the first of the works that wait for room.
	beatable bool

	// works are what was found out about the blocked works that may run in the
	// unit, without those that are held; nil without TriggerBlocked.
	works workChecks

	// waits is whether a candidate waits for its turn still (simulatedAfter).
	waits bool

	// checkedWork is whether the works of the window were checked, and lastWork
	// the Planner.AfterWork of the window after it.
	checkedWork bool
	lastWork    *BlockedWork
}

// Plan returns the drain of a node of u, or nil, and the skips: the unit when
// nothing in it is worth a drain, then the nodes that are no candidate by node
// ID, then the refused candidates in their order: the least used first, those of
// Last after the others.
//
// The plan is that of the first candidate that is accepted. With TriggerBlocked
// it is the one for the work that comes first in Blocked, of several candidates
// that make room for it the first. The search ends at a candidate no later one
// can beat, and the candidates after it have no skip, as those before it that
// make room only for later work. A candidate that runs work of a higher priority
// than all the blocked work is refused before everything else.
//
// A candidate whose drain improves too little is refused before any
// simulation. The others are first checked by CPU and memory only, which is
// cheap, and then with the scheduler checks. Those that pass the first check
// when Budget is used up are skipped with KindSimulationLimit, and so are those
// HoldLast holds back. An error is that of ctx or of a read of the state.
func (p *Planner) Plan(ctx context.Context, u *Unit) (*Plan, []Skip, error) {
	found, err := p.search(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	return found.plan, found.skips, nil
}

// search is Plan.
func (p *Planner) search(ctx context.Context, u *Unit) (*unitPlan, error) {
	found := &unitPlan{}
	skip := func(n *Node, refusal Refusal, simulated bool) {
		s := Skip{NodePool: u.Pool, Datacenter: u.Datacenter, Kind: refusal.Kind, Reason: refusal.Reason, Simulated: simulated}
		if n != nil {
			s.NodeID, s.NodeName = n.ID, n.Name
		}
		found.skips = append(found.skips, s)
	}

	budget := cmp.Or(p.Budget, newBudget(0, 0))
	budget.startUnit()
	newSimulation := func() Simulation {
		return &countedSimulation{Simulation: p.NewSimulation(), budget: budget}
	}
	// limit is why the next candidate may not start its scheduler checks. What
	// the check of the works uses does not count for the first one.
	limit := budget.refusal()

	var works []*BlockedWork
	if p.forBlockedWork() {
		if p.NewSimulation != nil {
			found.works = workChecks{}
			works, found.lastWork = p.unitWork(u, found.works)
			if limit.Refused() {
				found.works.notChecked(limit.Reason, works...)
			} else if len(works) > 0 {
				var err error
				if works, err = p.waitingWork(ctx, newSimulation(), budget, u, works, found.works); err != nil {
					return nil, err
				}
				found.checkedWork = true
			}
		}
		if len(works) == 0 {
			skip(nil, Refusal{KindNoBlockedWork, reasonNoBlockedWork}, false)
			return found, nil
		}
	} else if f := Fragmentation(u.Nodes).Max(); f < p.Config.FragmentationThreshold {
		skip(nil, Refusal{KindBelowThreshold, fmt.Sprintf("fragmentation %.3f below threshold %.3f", f, p.Config.FragmentationThreshold)}, false)
		return found, nil
	}

	nodes := slices.Clone(u.Nodes)
	slices.SortFunc(nodes, func(a, b *Node) int { return strings.Compare(a.ID, b.ID) })

	type candidate struct {
		node        *Node
		utilization float64
		last        int // 1 for a node of Last
	}
	var candidates []candidate
	for _, n := range nodes {
		if kind, reason := p.candidacy(n); kind != "" {
			skip(n, Refusal{kind, reason}, false)
			continue
		}
		c := candidate{node: n, utilization: utilization(n)}
		if p.Last[n.ID] {
			c.last = 1
		}
		candidates = append(candidates, c)
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		return cmp.Or(
			cmp.Compare(a.last, b.last),
			cmp.Compare(a.utilization, b.utilization),
			strings.Compare(a.node.ID, b.node.ID),
		)
	})

	largest := LargestFree(u.Nodes)
	checked := false // a candidate that is not of Last
	for _, c := range candidates {
		// This needs no simulation, so it is told whatever is left of the budget.
		mayServe, refusal := notOutranked(c.node, works)
		if refusal.Refused() {
			found.works.refused(reasonWorkOutranked, works...)
			skip(c.node, refusal, false)
			continue
		}

		// evaluate would refuse it too, after the simulation. In a unit with
		// nothing to gain that is one simulation over all nodes per candidate.
		if refusal := p.lowImprovement(p.improvement(largest, c.node)); refusal.Refused() {
			skip(c.node, refusal, false)
			continue
		}

		// The cheap check picks the targets by CPU and memory only, so it can
		// refuse a candidate the scheduler checks would accept: the scheduler
		// may spread the allocations over other targets, where the last one
		// still fits or the largest free block stays. That errs on the safe
		// side: a node is left alone, none is drained without the full check.
		plan, refusal, err := p.evaluate(ctx, u, c.node, nil, nil, nil)
		if err != nil {
			return nil, err
		}
		if refusal.Refused() {
			skip(c.node, refusal, false)
			continue
		}
		if p.NewSimulation == nil {
			found.plan = plan
			return found, nil
		}

		if limit.Refused() {
			skip(c.node, limit, false)
			continue
		}
		if p.HoldLast && checked && c.last == 1 {
			skip(c.node, Refusal{KindSimulationLimit, reasonTurnWaits}, false)
			continue
		}
		checked = checked || c.last == 0
		found.works.refused(reasonWorkOutranked, works[len(mayServe):]...)
		plan, refusal, err = p.evaluate(ctx, u, c.node, newSimulation, mayServe, found.works)
		if err != nil {
			return nil, err
		}
		limit = budget.refusal()

		switch {
		case !refusal.Refused():
			if found.plan != nil {
				found.passed = append(found.passed, found.plan.NodeID)
			}
			found.plan = plan
			found.beatable = plan.Work != nil && plan.Work != works[0]
			if !found.beatable {
				return found, nil
			}
			// Only room for earlier work beats the plan.
			works = works[:slices.Index(works, plan.Work)]
		case found.plan != nil && refusal.Kind == KindBlockedWorkNoFit:
			// It was asked about the earlier work only.
			found.passed = append(found.passed, c.node.ID)
		default:
			skip(c.node, refusal, true)
		}
	}
	return found, nil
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
// (KindLowImprovement, then KindWouldGrow, then KindScoreLoss) comes with the
// simulated plan, for its numbers; the refusals of Simulate with nil.
//
// KindWouldGrow is about the nodes that stay in the unit: the moved work must
// not take from their largest free block of either dimension. A drained node
// that stays eligible is one of them, so its own block can make up for it, and
// then the fragmentation of no dimension grows. One that leaves the unit counts
// neither before nor after.
//
// max_score_loss is about each allocation by itself: the gain of one does not
// pay for the loss of another. An allocation without scores loses nothing.
//
// With TriggerBlocked a drain is worth it for the blocked work it makes room for
// (Plan.Work), and neither KindLowImprovement nor KindWouldGrow applies. The work
// must fit on the drained node by every check of the scheduler, after the
// simulated moves; otherwise the refusal is KindBlockedWorkNoFit. It comes
// without a plan when the work would not fit even without a look at where the
// allocations of the node go. When no work waits for room in u, the refusal is
// KindNoBlockedWork, with a nil plan. An allocation of a group that is blocked
// must not run on candidate: that is KindBlockedGroup, one of the checks of the
// candidacy.
//
// Work is never moved for blocked work of a lower priority: with TriggerBlocked,
// work whose priority is below that of a job with an allocation that would move is
// out for candidate. When that leaves none, the refusal is
// KindBlockedWorkPriority, with a nil plan and before any simulation of the drain.
func (p *Planner) Evaluate(ctx context.Context, u *Unit, candidate *Node) (*Plan, Refusal, error) {
	if !p.forBlockedWork() {
		return p.evaluate(ctx, u, candidate, p.NewSimulation, nil, nil)
	}
	if p.NewSimulation == nil {
		return nil, Refusal{KindNoBlockedWork, reasonNoBlockedWork}, nil
	}
	works, _ := p.unitWork(u, nil)
	works, err := p.waitingWork(ctx, p.NewSimulation(), newBudget(0, 0), u, works, nil)
	if err != nil {
		return nil, Refusal{}, err
	}
	works, refusal := notOutranked(candidate, works)
	if refusal.Refused() {
		return nil, refusal, nil
	}
	return p.evaluate(ctx, u, candidate, p.NewSimulation, works, nil)
}

// evaluate is Evaluate with the simulations of newSimulation, for works, the
// blocked work that waits for room in u. Without newSimulation it checks CPU and
// memory only, and no work. Why candidate is no drain for a work is recorded in
// checks.
func (p *Planner) evaluate(ctx context.Context, u *Unit, candidate *Node, newSimulation func() Simulation, works []*BlockedWork, checks workChecks) (*Plan, Refusal, error) {
	var sim Simulation
	forWork := false
	if newSimulation != nil {
		sim, forWork = newSimulation(), p.forBlockedWork()
	}
	if forWork {
		// Most work that will not fit is found here, without the simulation of
		// the drain.
		vacated := newSimulation()
		vacated.Vacate(candidate.moving()...)
		var refusal Refusal
		var err error
		if works, refusal, err = roomFor(ctx, vacated, candidate, works, len(works), checks); err != nil || refusal.Refused() {
			return nil, refusal, err
		}
	}

	d, refusal, err := p.simulate(ctx, u, candidate, sim)
	if err != nil || refusal.Refused() {
		checks.refused(reasonDrainRefused+string(refusal.Kind), works...)
		return nil, refusal, err
	}
	if refusal := p.lowImprovement(d.plan.Improvement); refusal.Refused() {
		return d.plan, refusal, nil
	}
	if !p.forBlockedWork() {
		if d.after.CPU < d.before.CPU {
			return d.plan, Refusal{KindWouldGrow, "the largest free block of CPU would shrink"}, nil
		}
		if d.after.MemoryMB < d.before.MemoryMB {
			return d.plan, Refusal{KindWouldGrow, "the largest free block of memory would shrink"}, nil
		}
	}
	if d.plan.MaxScoreLoss > p.Config.MaxScoreLoss+scoreEpsilon {
		checks.refused(reasonDrainRefused+string(KindScoreLoss), works...)
		return d.plan, d.worst.refusal(p.Config.MaxScoreLoss), nil
	}
	if forWork {
		fit, refusal, err := roomFor(ctx, sim, candidate, works, 1, checks)
		if err != nil {
			return nil, Refusal{}, err
		}
		if refusal.Refused() {
			return d.plan, refusal, nil
		}
		d.plan.Work = fit[0]
	}
	return d.plan, Refusal{}, nil
}

// drainedNodeLeaves returns whether a drained node leaves its unit.
func (p *Planner) drainedNodeLeaves() bool { return p.Config.AfterDrain == AfterDrainIneligible }

// improvement returns Plan.Improvement of the drain of n, a node of a unit
// whose LargestFree is largest.
func (p *Planner) improvement(largest Resources, n *Node) float64 {
	if p.drainedNodeLeaves() {
		return 0
	}
	return Growth(largest, n)
}

// lowImprovement returns the refusal of a drain that improves by less than
// min_improvement. The limit does not apply when the drained node leaves the
// unit: then the drain is worth it for the node that is freed. Nor does it with
// TriggerBlocked.
func (p *Planner) lowImprovement(improvement float64) Refusal {
	if p.forBlockedWork() || p.drainedNodeLeaves() || improvement+improvementEpsilon >= p.Config.MinImprovement {
		return Refusal{}
	}
	return Refusal{KindLowImprovement, fmt.Sprintf("expected improvement %.3f below min_improvement %.3f", improvement, p.Config.MinImprovement)}
}

// Simulate simulates the drain of candidate, a node of u: where each
// allocation that moves fits, the hints, and the fragmentation before and
// after. It never refuses on the acceptance: a plan that would shrink the
// largest free block, improve too little or cost an allocation too much of its
// score is returned without a refusal. It refuses a node that is not one of u
// (KindNotInUnit), a node without an allocation that moves (KindNoAllocation),
// an allocation that fits no other node (KindNoFit) and one of a job that does
// not place its current version yet (KindDeployment), with a nil plan.
//
// An allocation goes to the target the scheduler scores highest, of those it
// could be placed on within max_target_utilization. An error is that of ctx,
// checked before each allocation, or of a read of the state.
func (p *Planner) Simulate(ctx context.Context, u *Unit, candidate *Node) (*Plan, Refusal, error) {
	d, refusal, err := p.simulate(ctx, u, candidate, p.newSimulation())
	return d.plan, refusal, err
}

// simulatedDrain is a plan with what the acceptance reads beside it.
type simulatedDrain struct {
	plan *Plan

	// before and after are the LargestFree, now and after the drain, of the
	// nodes that stay in the unit.
	before, after Resources

	// worst is the move with the largest loss of score, nil when none loses.
	worst *scoreLoss
}

// simulate is Simulate with sim, nil to check CPU and memory only. With a
// refusal or an error the drain is the zero value.
func (p *Planner) simulate(ctx context.Context, u *Unit, candidate *Node, sim Simulation) (simulatedDrain, Refusal, error) {
	if !slices.ContainsFunc(u.Nodes, func(n *Node) bool { return n.ID == candidate.ID }) {
		return simulatedDrain{}, Refusal{KindNotInUnit, fmt.Sprintf("node %s is not a node of the unit %s/%s", candidate.ID, u.Pool, u.Datacenter)}, nil
	}
	moving := candidate.moving()
	if len(moving) == 0 {
		return simulatedDrain{}, Refusal{KindNoAllocation, reasonNoAlloc}, nil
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

	// The nodes that stay in the unit: an eligible candidate too, emptied of
	// what moves.
	largest := LargestFree(u.Nodes)
	before, expected := largest, targets
	if p.drainedNodeLeaves() {
		before = LargestFree(targets) // no move is placed yet
	} else {
		emptied := *candidate
		emptied.Used = candidate.staying()
		expected = append(slices.Clone(targets), &emptied)
	}

	plan := &Plan{
		NodeID:      candidate.ID,
		NodeName:    candidate.Name,
		NodePool:    u.Pool,
		Datacenter:  u.Datacenter,
		Scope:       u.Scope,
		Improvement: p.improvement(largest, candidate),
		Utilization: utilization(candidate),
		Hints:       map[string]string{},
	}
	var worst *scoreLoss
	for _, a := range moving {
		if err := ctx.Err(); err != nil {
			return simulatedDrain{}, Refusal{}, err
		}
		if sim != nil {
			if err := sim.Begin(a); err != nil {
				refusal, err := beginRefusal(a, err)
				return simulatedDrain{}, refusal, err
			}
		}
		target, placement, reasons := p.pickTarget(u.Scope, candidate, a, targets, sim)
		if target == nil {
			reason := fmt.Sprintf("allocation %s fits no other node", a.ID)
			if sim != nil {
				reason += ": " + noFitDetail(reasons)
			}
			return simulatedDrain{}, Refusal{KindNoFit, reason}, nil
		}
		move := Move{AllocID: a.ID, TargetNodeID: target.ID}
		if sim != nil {
			// Before Place, which ends the checks of the allocation.
			current, err := sim.Current()
			if err != nil {
				return simulatedDrain{}, Refusal{}, fmt.Errorf("rebalancer: scoring allocation %s on its node: %w", a.ID, err)
			}
			sim.Place(placement)
			if current.Feasible {
				move.Scored = true
				move.ScoreBefore, move.ScoreAfter = current.Preference(), placement.Preference()
				plan.ScoreChange += move.ScoreAfter - move.ScoreBefore
				if loss := move.ScoreBefore - move.ScoreAfter; loss > plan.MaxScoreLoss {
					plan.MaxScoreLoss = loss
					worst = &scoreLoss{alloc: a, target: target.Name, loss: loss, before: current.Parts, after: placement.Parts}
				}
			}
		}
		target.Used.CPU += a.Resources.CPU
		target.Used.MemoryMB += a.Resources.MemoryMB

		plan.Moves = append(plan.Moves, move)
		if structs.RebalanceHintApplies(u.Scope, a.Narrow) {
			plan.Hints[a.ID] = candidate.Datacenter
		}
	}

	plan.Before = Fragmentation(u.Nodes)
	plan.After = Fragmentation(expected)
	return simulatedDrain{plan: plan, before: before, after: LargestFree(expected), worst: worst}, Refusal{}, nil
}

// scoreLoss is a move that costs the allocation loss of its score. before and
// after are the parts of its score where it runs and on the target.
type scoreLoss struct {
	alloc         *Alloc
	target        string // the name of the node
	loss          float64
	before, after map[string]float64
}

// refusal returns the refusal of the move for the limit max_score_loss, which
// the loss is above.
func (l *scoreLoss) refusal(limit float64) Refusal {
	part, decimals := l.part(), decimalsAbove(l.loss, limit)
	return Refusal{KindScoreLoss, fmt.Sprintf("allocation %s of %s/%s group %s would lose %.*f of its score on node %s, more than max_score_loss %g: %s %.*f -> %.*f",
		l.alloc.ID, l.alloc.Namespace, l.alloc.JobID, l.alloc.Group, decimals, l.loss, l.target, limit,
		part, decimals, l.before[part], decimals, l.after[part])}
}

// decimalsAbove returns how many decimals v, a number above limit, needs to read
// larger than it: at least 2.
func decimalsAbove(v, limit float64) int {
	const most = 17 // enough for every difference of two scores
	for decimals := 2; decimals < most; decimals++ {
		rounded, err := strconv.ParseFloat(strconv.FormatFloat(v, 'f', decimals, 64), 64)
		if err == nil && rounded > limit {
			return decimals
		}
	}
	return most
}

// part returns the part of the score that lost most, the first by name of equal
// ones. How full the node is counts in no loss (scheduler.Placement.Preference).
func (l *scoreLoss) part() string {
	names := slices.Concat(slices.Collect(maps.Keys(l.before)), slices.Collect(maps.Keys(l.after)))
	slices.Sort(names)
	worst, most := "", 0.0
	for _, name := range names {
		if loss := l.before[name] - l.after[name]; name != scheduler.BinPackScorer && loss > most {
			worst, most = name, loss
		}
	}
	return worst
}

// beginRefusal returns the refusal of a candidate whose allocation a the
// scheduler would not replace as simulated, or err when it is a failure.
func beginRefusal(a *Alloc, err error) (Refusal, error) {
	switch {
	case errors.Is(err, scheduler.ErrNotCurrentVersion):
		return Refusal{KindDeployment, fmt.Sprintf("job %s/%s does not place its current version yet", a.Namespace, a.JobID)}, nil
	case errors.Is(err, scheduler.ErrNoPlacement):
		// The job was stopped, or the group scaled to 0, and the scheduler
		// has not stopped the allocation yet.
		return Refusal{KindNoFit, fmt.Sprintf("allocation %s fits no other node: job %s/%s places no replacement of it", a.ID, a.Namespace, a.JobID)}, nil
	default:
		return Refusal{}, fmt.Errorf("rebalancer: simulating the move of allocation %s: %w", a.ID, err)
	}
}

// noFitDetail returns how many nodes were checked for an allocation, and the
// most frequent reasons against them. reasons counts the nodes by reason.
func noFitDetail(reasons map[string]int) string {
	checked := 0
	for _, nodes := range reasons {
		checked += nodes
	}
	names := slices.SortedFunc(maps.Keys(reasons), func(a, b string) int {
		return cmp.Or(cmp.Compare(reasons[b], reasons[a]), strings.Compare(a, b))
	})
	parts := []string{fmt.Sprintf("%d nodes checked", checked)}
	for _, name := range names[:min(len(names), maxNoFitReasons)] {
		parts = append(parts, fmt.Sprintf("%s (%d)", name, reasons[name]))
	}
	return strings.Join(parts, ", ")
}

// pickTarget returns the target a takes, with its placement when sim is set,
// or nil and the number of refused targets by reason. Of the targets the scope
// allows, that stay within max_target_utilization and that sim finds feasible,
// the one with the highest score wins. Between equal scores, and without sim,
// it is the one with the least memory left after the move, then the least CPU
// left, then the lowest node ID. targets are sorted by node ID.
func (p *Planner) pickTarget(scope string, candidate *Node, a *Alloc, targets []*Node, sim Simulation) (*Node, scheduler.Placement, map[string]int) {
	reasons := map[string]int{}
	var best *Node
	var bestPlacement scheduler.Placement
	var bestMem, bestCPU int64
	for _, t := range targets {
		if !allowedTarget(scope, candidate, a, t) {
			continue
		}
		if !p.withinTargetUtilization(a, t) {
			reasons[reasonTargetUtilization]++
			continue
		}
		var placement scheduler.Placement
		if sim != nil {
			if placement = sim.On(t); !placement.Feasible {
				reasons[placement.Reason]++
				continue
			}
		}

		mem := t.Capacity.MemoryMB - t.Used.MemoryMB - a.Resources.MemoryMB
		cpu := t.Capacity.CPU - t.Used.CPU - a.Resources.CPU
		if best != nil {
			gain := placement.Score - bestPlacement.Score
			tighter := mem < bestMem || (mem == bestMem && cpu < bestCPU)
			if gain < -scoreEpsilon || (gain <= scoreEpsilon && !tighter) {
				continue
			}
		}
		best, bestPlacement, bestMem, bestCPU = t, placement, mem, cpu
	}
	return best, bestPlacement, reasons
}

// withinTargetUtilization returns whether target, with the moves planned so
// far, stays within max_target_utilization with a, in both dimensions.
func (p *Planner) withinTargetUtilization(a *Alloc, target *Node) bool {
	limit := p.Config.MaxTargetUtilization
	return float64(target.Used.CPU+a.Resources.CPU) <= limit*float64(target.Capacity.CPU) &&
		float64(target.Used.MemoryMB+a.Resources.MemoryMB) <= limit*float64(target.Capacity.MemoryMB)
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
