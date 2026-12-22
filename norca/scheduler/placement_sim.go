// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
)

const (
	// placementSimEvalID is the evaluation of the plan of every check. The
	// stack seeds its shuffle with the ID, so it must be there and fixed.
	placementSimEvalID = "00000000-0000-0000-0000-000000000000"

	// BinPackScorer is the name of the score of BinPackIterator in
	// Placement.Parts.
	BinPackScorer = "binpack"
)

// The reasons of PlacementCheck.On for a node the scheduler never gives to its
// stack, for one the stack refused without a word, and for a check that is no
// longer valid.
const (
	reasonNodeNotReady    = "node is not ready"
	reasonNodeDraining    = "node is draining"
	reasonNodeNotEligible = "node is not eligible"
	reasonNodePool        = "node is not in the node pool of the job"
	reasonNodeDatacenter  = "node is not in a datacenter of the job"
	reasonNodeRefused     = "node is not feasible"
	reasonStaleCheck      = "the check is older than the last simulated move"
)

// ErrNoPlacement is returned for an allocation the scheduler would not
// replace: its job is gone or stopped, or its group is gone or scaled to zero.
var ErrNoPlacement = errors.New("the job places no replacement of the allocation")

// ErrNotCurrentVersion is returned for an allocation of a group the job does
// not place its current version for yet: that version has canaries that are not
// promoted, or waits for approval. It is also returned for an allocation that
// runs the current version already, although the scheduler replaces that one
// with the current version.
var ErrNotCurrentVersion = errors.New("the job does not place its current version yet")

// PlacementSim answers where the generic scheduler could place the
// replacement of an allocation, on a snapshot plus the moves simulated so
// far. It writes nothing and needs no leadership. Not safe for concurrent use.
//
// It is an approximation of what the scheduler does with a migration. The
// scheduler ranks a random subset of the nodes, and may preempt; the
// simulation does neither. The quota is checked against the stored usage, which
// does not see the simulated moves: each move alone fits the quota, but several
// moves to a version of the job that needs more can exceed it together.
type PlacementSim struct {
	logger hclog.Logger

	// base is the state without any move.
	base PlacementState

	// state is base with the moves so far.
	state *placementSimState
}

// NewPlacementSim returns a simulation on s, which must not change while the
// simulation is used: a snapshot, not the live state store.
func NewPlacementSim(logger hclog.Logger, s PlacementState) *PlacementSim {
	return &PlacementSim{
		logger: logger,
		base:   s,
		state:  &placementSimState{PlacementState: s},
	}
}

// Allocation prepares the checks of the replacement of alloc, with the
// current version of its job. ErrNoPlacement when the job or its group is gone.
//
// ErrNotCurrentVersion when the scheduler would not place the current version
// for the group, which is so in two cases:
//   - The latest deployment of the job is of the current version, and the group
//     has canaries in it that are not promoted. The status does not matter: a
//     failed deployment counts until the job gets a new version.
//   - The approval gate holds the current version: its deployment waits for the
//     approval, or the version is gated, changes allocations and has no
//     deployment yet.
//
// An allocation that moved in this simulation is an error: it has left the
// node the check would start from.
func (s *PlacementSim) Allocation(alloc *structs.Allocation) (*PlacementCheck, error) {
	if _, moved := s.state.movedByID[alloc.ID]; moved {
		return nil, fmt.Errorf("allocation %s moved already in this simulation", alloc.ID)
	}

	job, err := s.base.JobByID(nil, alloc.Namespace, alloc.JobID)
	if err != nil {
		return nil, fmt.Errorf("failed to get job %q: %w", alloc.JobID, err)
	}
	if job.Stopped() {
		return nil, ErrNoPlacement
	}
	// The stack appends to slices of the job, and a scheduler worker may do
	// the same to the stored one at this moment.
	job = job.Copy()
	tg := job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil || tg.Count == 0 {
		return nil, ErrNoPlacement
	}

	current, err := s.placesCurrentVersion(job, tg)
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, ErrNotCurrentVersion
	}

	c := &PlacementCheck{sim: s, alloc: alloc, job: job, tg: tg, moves: len(s.state.moved)}
	c.hintFilter, c.hintName = migrateHintFilter(alloc)
	if c.stack, err = c.newStack(s.state); err != nil {
		return nil, err
	}
	c.newSettledTracker()
	return c, nil
}

// placesCurrentVersion returns whether the scheduler replaces an allocation of
// the group with the current version of the job. The reconciler answers it, on
// the state without any move.
func (s *PlacementSim) placesCurrentVersion(job *structs.Job, tg *structs.TaskGroup) (bool, error) {
	var deployment *structs.Deployment
	var err error
	if job.Type != structs.JobTypeBatch {
		deployment, err = s.base.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
		if err != nil {
			return false, fmt.Errorf("failed to get deployment of job %q: %w", job.ID, err)
		}
	}
	if deployment == nil && !job.Gated {
		return true, nil
	}

	// Only the gate looks at the allocations.
	var allocs []*structs.Allocation
	var tainted map[string]*structs.Node
	if job.Gated {
		if allocs, err = s.base.AllocsByJob(nil, job.Namespace, job.ID, true); err != nil {
			return false, fmt.Errorf("failed to get allocations of job %q: %w", job.ID, err)
		}
		if tainted, err = taintedNodes(s.base, allocs); err != nil {
			return false, fmt.Errorf("failed to get tainted nodes of job %q: %w", job.ID, err)
		}
	}
	reconciler := NewAllocReconciler(s.logger, gateDryRunUpdateFn, job.Type == structs.JobTypeBatch,
		job.ID, job, deployment, allocs, tainted, placementSimEvalID, job.Priority, true)
	reconciler.cancelUnneededDeployments()
	reconciler.computeGateHold()
	if reconciler.gateHold {
		return false, nil
	}
	return reconciler.deployment == nil ||
		!hasUnpromotedCanaries(reconciler.deployment.TaskGroups[tg.Name]), nil
}

// Place records that the allocation of c moves to the node of p: later checks see it there.
//
// p must be a feasible answer of c.On. For a refused node, and for a check that
// is older than the last move, nothing is recorded and an error is logged.
func (s *PlacementSim) Place(c *PlacementCheck, p Placement) {
	if c.stale() {
		s.logger.Error("simulated move that is not possible",
			"alloc_id", c.alloc.ID, "node_id", p.NodeID, "reason", reasonStaleCheck)
		return
	}
	if !p.Feasible {
		s.logger.Error("simulated move that is not possible",
			"alloc_id", c.alloc.ID, "node_id", p.NodeID, "reason", p.Reason)
		return
	}
	node, err := s.base.NodeByID(nil, p.NodeID)
	if err != nil || node == nil {
		s.logger.Error("failed to look up the node of a simulated move",
			"alloc_id", c.alloc.ID, "node_id", p.NodeID, "error", err)
		return
	}

	// Select again for the resources the replacement gets: its ports, cores
	// and device instances are taken for the checks after it.
	option := c.stack.selectNode(node)
	if option == nil {
		s.logger.Error("simulated move to a node that is not feasible",
			"alloc_id", c.alloc.ID, "node_id", p.NodeID, "reason", c.stack.refusal())
		return
	}

	resources := &structs.AllocatedResources{
		Tasks:          option.TaskResources,
		TaskLifecycles: option.TaskLifecycles,
		Shared:         structs.AllocatedSharedResources{DiskMB: int64(c.tg.EphemeralDisk.SizeMB)},
	}
	if option.AllocResources != nil {
		resources.Shared.Networks = option.AllocResources.Networks
		resources.Shared.Ports = option.AllocResources.Ports
	}
	s.state.move(&structs.Allocation{
		ID:                 c.alloc.ID,
		Namespace:          c.alloc.Namespace,
		EvalID:             placementSimEvalID,
		Name:               c.alloc.Name,
		JobID:              c.alloc.JobID,
		Job:                c.job,
		TaskGroup:          c.tg.Name,
		NodeID:             node.ID,
		NodeName:           node.Name,
		AllocatedResources: resources,
		DesiredStatus:      structs.AllocDesiredStatusRun,
		ClientStatus:       structs.AllocClientStatusPending,
	})
}

// PlacementCheck checks nodes for the replacement of one allocation. It is
// valid until the next Place of its simulation, and refuses to answer after it.
type PlacementCheck struct {
	sim   *PlacementSim
	alloc *structs.Allocation
	job   *structs.Job
	tg    *structs.TaskGroup

	// moves is the number of moves of the simulation when the check was made.
	moves int

	// hintFilter is the filter of the migrate hint of the allocation, nil
	// without one. hintName is the reason of the nodes it refuses.
	hintFilter func(*structs.Node) bool
	hintName   string

	// stack checks on the state with the moves so far.
	stack *placementSimStack

	// settled counts the partners of the required colocate rules that run
	// off the node of the allocation already, nil without such a rule.
	settled *allocAffinityTracker

	// unsettled is the name of a required colocate rule all partners of which
	// run on the node of the allocation, "" for none. No node is feasible then.
	unsettled string
}

// stale returns whether the simulation got a move after the check was made.
func (c *PlacementCheck) stale() bool {
	return c.moves != len(c.sim.state.moved)
}

// On checks one named node: ready, eligible, not draining, in the pool and
// datacenters of the job and on the migrate hint of the allocation, then every
// check of the stack without preemption. After a later Place no node is
// feasible.
//
// A required colocate rule must hold on two states: with the moves so far, and
// without any move and without the allocations of the node the allocation runs
// on. So the partner must run elsewhere already. The real moves have another
// order than the simulated ones, and of a pair that leaves the node together
// the first one could be blocked for good. An allocation that is the only match
// of its own rule may go anywhere.
func (c *PlacementCheck) On(node *structs.Node) Placement {
	if c.stale() {
		return Placement{NodeID: node.ID, Reason: reasonStaleCheck}
	}
	if reason := c.unavailable(node); reason != "" {
		return Placement{NodeID: node.ID, Reason: reason}
	}
	if c.hintFilter != nil && !c.hintFilter(node) {
		return Placement{NodeID: node.ID, Reason: c.hintName}
	}

	p := c.stack.check(node)
	if p.Feasible && c.unsettled != "" {
		return Placement{NodeID: node.ID, Reason: c.unsettled}
	}
	if p.Feasible && c.settled != nil {
		if ok, reason := c.settled.satisfiesRequired(node); !ok {
			return Placement{NodeID: node.ID, Reason: reason}
		}
	}
	return p
}

// Current scores the node the allocation runs on. It does not check that the node
// is ready and eligible. The migrate hint is about the replacement only and does
// not count. An error after a later Place.
//
// After earlier moves it checks the node in two states, with the moves so far
// and without any, and returns the feasible placement with the higher
// Preference, the one with the moves when they are equal. An earlier move can
// lower the score, or make the node infeasible, when it takes the partner of a
// colocate rule away: that partner is there today, so the allocation does lose
// it. An earlier move can also raise the score, when it takes another allocation
// of the group away: the allocation then gives up a node of its own.
//
// The placement is not feasible when the node is feasible in neither state, for
// example because the job has a new constraint.
func (c *PlacementCheck) Current() (Placement, error) {
	if c.stale() {
		return Placement{}, errors.New(reasonStaleCheck)
	}
	node, err := c.sim.base.NodeByID(nil, c.alloc.NodeID)
	if err != nil {
		return Placement{}, fmt.Errorf("failed to get node %s: %w", c.alloc.NodeID, err)
	}
	if node == nil {
		return Placement{}, fmt.Errorf("node %s of allocation %s does not exist", c.alloc.NodeID, c.alloc.ID)
	}
	if reason := c.outsideJob(node); reason != "" {
		return Placement{NodeID: node.ID, Reason: reason}, nil
	}

	moved := c.stack.check(node)
	if c.moves == 0 {
		return moved, nil
	}
	stack, err := c.newStack(&placementSimState{PlacementState: c.sim.base})
	if err != nil {
		return Placement{}, err
	}
	today := stack.check(node)
	if moved.Feasible && (!today.Feasible || moved.Preference() >= today.Preference()) {
		return moved, nil
	}
	return today, nil
}

// unavailable returns why the scheduler does not consider the node for the
// job, "" if it does: the filter of readyNodesInDCsAndPool.
func (c *PlacementCheck) unavailable(node *structs.Node) string {
	switch {
	case node.Status != structs.NodeStatusReady:
		return reasonNodeNotReady
	case node.DrainStrategy != nil:
		return reasonNodeDraining
	case !node.Ready():
		return reasonNodeNotEligible
	default:
		return c.outsideJob(node)
	}
}

// outsideJob returns why the node is not one of the job, "" if it is.
func (c *PlacementCheck) outsideJob(node *structs.Node) string {
	switch {
	case c.job.NodePool != "" && !node.IsInPool(c.job.NodePool):
		return reasonNodePool
	case !node.IsInAnyDC(c.job.Datacenters):
		return reasonNodeDatacenter
	default:
		return ""
	}
}

// newPlan returns the plan of a check: it stops the allocation, as the
// scheduler does before it places the replacement.
func (c *PlacementCheck) newPlan() *structs.Plan {
	plan := (&structs.Evaluation{ID: placementSimEvalID, Priority: c.job.Priority}).MakePlan(c.job)
	// The stop is a shallow copy that gets a new state appended, which must
	// not go into the array of the stored allocation.
	stopped := *c.alloc
	stopped.AllocStates = slices.Clip(stopped.AllocStates)
	plan.AppendStoppedAlloc(&stopped, allocMigrating, "", "")
	return plan
}

// newStack returns a stack for the replacement on the state. A stack serves
// one allocation only: it reads the allocations of the job once, and takes a
// job for the one it has when only the version number is equal.
func (c *PlacementCheck) newStack(state *placementSimState) (*placementSimStack, error) {
	pool, err := state.NodePoolByName(nil, c.job.NodePool)
	if err != nil {
		return nil, fmt.Errorf("failed to get job node pool %q: %w", c.job.NodePool, err)
	}
	_, schedConfig, err := state.SchedulerConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get scheduler configuration: %w", err)
	}

	options := getSelectOptions(c.alloc, nil)
	options.AllocName = c.alloc.Name

	ctx := NewEvalContext(nil, state, c.newPlan(), c.sim.logger)
	stack := NewGenericStack(false, ctx)
	stack.SetJob(c.job)
	stack.SetSchedulerConfiguration(schedConfig.WithNodePool(pool))
	return &placementSimStack{ctx: ctx, stack: stack, tg: c.tg, options: options}, nil
}

// newSettledTracker sets settled and unsettled.
func (c *PlacementCheck) newSettledTracker() {
	required := func(a *structs.AllocAffinity) bool { return a.Required }
	if !slices.ContainsFunc(c.tg.Colocate, required) {
		return
	}
	c.settled = c.newColocateTracker(c.alloc.NodeID)

	// Without any match, a rule that selects its own group lets the
	// allocation go anywhere, as the first one of its group. That holds only
	// if nothing matches on the hidden node either.
	first := func(r *allocAffinityRule) bool { return r.rule.Required && r.selfMatch && r.total <= 0 }
	if !slices.ContainsFunc(c.settled.current.rules, first) {
		return
	}
	all := c.newColocateTracker("")
	if err := all.current.err; err != nil {
		c.unsettled = "colocate/separate: " + err.Error()
		return
	}
	for i, r := range c.settled.current.rules {
		if first(r) && all.current.rules[i].total > 0 {
			c.unsettled = r.name
			return
		}
	}
}

// newColocateTracker returns a tracker of the colocate rules on the state
// without any move, without the allocations of hiddenNode, "" for none, and
// without the allocation of c.
func (c *PlacementCheck) newColocateTracker(hiddenNode string) *allocAffinityTracker {
	// The separate rules are not part of this check.
	tg := *c.tg
	tg.Separate = nil
	ctx := NewEvalContext(nil, &placementSimState{
		PlacementState: c.sim.base,
		hiddenNode:     hiddenNode,
	}, c.newPlan(), c.sim.logger)
	tracker := newAllocAffinityTracker(ctx)
	tracker.SetJob(c.job)
	tracker.SetTaskGroup(&tg)
	return tracker
}

// placementSimStack is a generic stack that gets one node at a time, so that
// neither its shuffle nor its limit has an effect.
type placementSimStack struct {
	ctx     *EvalContext
	stack   *GenericStack
	tg      *structs.TaskGroup
	options *SelectOptions
}

// selectNode runs the stack on the node, and returns nil if it is refused.
func (s *placementSimStack) selectNode(node *structs.Node) *RankedNode {
	// The answer must not depend on which nodes were asked about before. The
	// spread iterator remembers the lowest score of them. The eligibility
	// remembers the result of their computed class, which does not cover
	// everything the checks look at, such as the health of a driver.
	s.stack.spread.lowestSpreadBoost = -1.0
	s.ctx.eligibility = nil
	s.stack.SetNodes([]*structs.Node{node})
	return s.stack.Select(s.tg, s.options)
}

// check returns the placement on the node.
func (s *placementSimStack) check(node *structs.Node) Placement {
	option := s.selectNode(node)
	if option == nil {
		return Placement{NodeID: node.ID, Reason: s.refusal()}
	}

	p := Placement{NodeID: node.ID, Feasible: true, Score: option.FinalScore}
	metrics := s.ctx.Metrics()
	metrics.PopulateScoreMetaData()
	if meta := metrics.MaxNormScore(); meta != nil {
		p.Parts = meta.Scores
		// Several scorers report a 0 when they have nothing to say.
		maps.DeleteFunc(p.Parts, func(scorer string, score float64) bool {
			return score == 0 && scorer != BinPackScorer
		})
	}
	return p
}

// refusal returns why the last selectNode refused the node. The metrics are
// about this one node, so they hold one reason.
func (s *placementSimStack) refusal() string {
	metrics := s.ctx.Metrics()
	switch {
	case len(metrics.QuotaExhausted) > 0:
		return "quota: " + strings.Join(metrics.QuotaExhausted, ", ")
	case len(metrics.ConstraintFiltered) > 0:
		return firstKey(metrics.ConstraintFiltered)
	case len(metrics.DimensionExhausted) > 0:
		return firstKey(metrics.DimensionExhausted)
	default:
		return reasonNodeRefused
	}
}

// firstKey returns the first key of m in their order.
func firstKey(m map[string]int) string {
	return slices.Min(slices.Collect(maps.Keys(m)))
}

// Placement is the answer about one node.
type Placement struct {
	NodeID   string
	Feasible bool
	Reason   string             // why not, the text of the scheduler ("distinct_hosts", "memory", ...)
	Score    float64            // the normalized score the scheduler ranks by
	Parts    map[string]float64 // by scorer: "binpack", "node-affinity", "allocation-spread", ...; a scorer that gave 0 is left out, except "binpack"
}

// Preference is the sum of Parts without "binpack": what the job asked for,
// not how full the node is.
func (p Placement) Preference() float64 {
	sum := 0.0
	// In a fixed order: the last digits of a sum of floats depend on it.
	for _, scorer := range slices.Sorted(maps.Keys(p.Parts)) {
		if scorer != BinPackScorer {
			sum += p.Parts[scorer]
		}
	}
	return sum
}
