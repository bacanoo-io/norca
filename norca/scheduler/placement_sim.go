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

	// binPackScorerName is the name of the score of BinPackIterator.
	binPackScorerName = "binpack"

	// classIneligibleReason is what FeasibilityWrapper reports for a node
	// whose class was refused before.
	classIneligibleReason = "computed class ineligible"
)

// The reasons of PlacementCheck.On for a node the scheduler never gives to its
// stack, and for one the stack refused without a word.
const (
	reasonNodeNotReady    = "node is not ready"
	reasonNodeDraining    = "node is draining"
	reasonNodeNotEligible = "node is not eligible"
	reasonNodePool        = "node is not in the node pool of the job"
	reasonNodeDatacenter  = "node is not in a datacenter of the job"
	reasonNodeRefused     = "node is not feasible"
)

// ErrNoPlacement is returned for an allocation the scheduler would not
// replace: its job is gone or stopped, or its group is gone or scaled to zero.
var ErrNoPlacement = errors.New("the job places no replacement of the allocation")

// PlacementSim answers where the generic scheduler could place the
// replacement of an allocation, on a snapshot plus the moves simulated so
// far. It writes nothing and needs no leadership. Not safe for concurrent use.
//
// It is an approximation of what the scheduler does with a migration. The
// scheduler ranks a random subset of the nodes, and may preempt; the
// simulation does neither.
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

	c := &PlacementCheck{sim: s, alloc: alloc, job: job, tg: tg}
	if c.stack, err = c.newStack(s.state); err != nil {
		return nil, err
	}
	c.settled = c.newSettledTracker()
	return c, nil
}

// Place records that the allocation of c moves to the node of p: later checks see it there.
//
// p must be a feasible answer of c.On. For a refused node, and for an
// allocation that moved already, nothing is recorded and an error is logged.
func (s *PlacementSim) Place(c *PlacementCheck, p Placement) {
	if _, moved := s.state.movedByID[c.alloc.ID]; moved || !p.Feasible {
		s.logger.Error("simulated move that is not possible",
			"alloc_id", c.alloc.ID, "node_id", p.NodeID, "moved_already", moved, "reason", p.Reason)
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
			"alloc_id", c.alloc.ID, "node_id", p.NodeID, "reason", c.stack.refusal(node))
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
// valid until the next Place of its simulation.
type PlacementCheck struct {
	sim   *PlacementSim
	alloc *structs.Allocation
	job   *structs.Job
	tg    *structs.TaskGroup

	// stack checks on the state with the moves so far.
	stack *placementSimStack

	// settled counts the partners of the required colocate rules that run
	// off the node of the allocation already, nil without such a rule.
	settled *allocAffinityTracker
}

// On checks one named node: ready, eligible, not draining, in the pool and
// datacenters of the job, then every check of the stack without preemption.
//
// A required colocate rule must hold on two states: with the moves so far, and
// without any move and without the allocations of the node the allocation runs
// on. So the partner must run elsewhere already. The real moves have another
// order than the simulated ones, and of a pair that leaves the node together
// the first one could be blocked for good.
func (c *PlacementCheck) On(node *structs.Node) Placement {
	if reason := c.unavailable(node); reason != "" {
		return Placement{NodeID: node.ID, Reason: reason}
	}

	p := c.stack.check(node)
	if p.Feasible && c.settled != nil {
		if ok, reason := c.settled.satisfiesRequired(node); !ok {
			return Placement{NodeID: node.ID, Reason: reason}
		}
	}
	return p
}

// Current scores the node the allocation runs on, without its moves and
// without the check that the node is ready and eligible.
//
// The placement is not feasible when the scheduler would not place the
// allocation there today, for example because its job has a new constraint.
func (c *PlacementCheck) Current() (Placement, error) {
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

	stack, err := c.newStack(&placementSimState{PlacementState: c.sim.base})
	if err != nil {
		return Placement{}, err
	}
	return stack.check(node), nil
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
	return &placementSimStack{
		ctx:          ctx,
		stack:        stack,
		tg:           c.tg,
		options:      options,
		classReasons: make(map[string]string),
	}, nil
}

// newSettledTracker returns the tracker of PlacementCheck.settled.
func (c *PlacementCheck) newSettledTracker() *allocAffinityTracker {
	required := func(a *structs.AllocAffinity) bool { return a.Required }
	if !slices.ContainsFunc(c.tg.Colocate, required) {
		return nil
	}

	// The separate rules are not part of this check.
	tg := *c.tg
	tg.Separate = nil
	ctx := NewEvalContext(nil, &placementSimState{
		PlacementState: c.sim.base,
		hiddenNode:     c.alloc.NodeID,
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

	// classReasons is why each refused computed class was refused.
	classReasons map[string]string
}

// selectNode runs the stack on the node, and returns nil if it is refused.
func (s *placementSimStack) selectNode(node *structs.Node) *RankedNode {
	// The spread iterator remembers the lowest score of the nodes before. A
	// score must not depend on which nodes were asked about.
	s.stack.spread.lowestSpreadBoost = -1.0
	s.stack.SetNodes([]*structs.Node{node})
	return s.stack.Select(s.tg, s.options)
}

// check returns the placement on the node.
func (s *placementSimStack) check(node *structs.Node) Placement {
	option := s.selectNode(node)
	if option == nil {
		return Placement{NodeID: node.ID, Reason: s.refusal(node)}
	}

	p := Placement{NodeID: node.ID, Feasible: true, Score: option.FinalScore}
	metrics := s.ctx.Metrics()
	metrics.PopulateScoreMetaData()
	if meta := metrics.MaxNormScore(); meta != nil {
		p.Parts = meta.Scores
		// Several scorers report a 0 when they have nothing to say.
		maps.DeleteFunc(p.Parts, func(scorer string, score float64) bool {
			return score == 0 && scorer != binPackScorerName
		})
	}
	return p
}

// refusal returns why the last selectNode refused the node. The metrics are
// about this one node, so they hold one reason.
func (s *placementSimStack) refusal(node *structs.Node) string {
	metrics := s.ctx.Metrics()
	reason := reasonNodeRefused
	switch {
	case len(metrics.QuotaExhausted) > 0:
		reason = "quota: " + strings.Join(metrics.QuotaExhausted, ", ")
	case len(metrics.ConstraintFiltered) > 0:
		reason = firstKey(metrics.ConstraintFiltered)
	case len(metrics.DimensionExhausted) > 0:
		reason = firstKey(metrics.DimensionExhausted)
	}

	class := node.ComputedClass
	if reason == classIneligibleReason {
		if first, ok := s.classReasons[class]; ok {
			return first
		}
		return reason
	}
	// Only the refusal that made the class ineligible speaks for the class.
	if _, ok := s.classReasons[class]; !ok && s.classIneligible(class) {
		s.classReasons[class] = reason
	}
	return reason
}

// classIneligible returns whether the nodes of the class are refused for their
// class from now on.
func (s *placementSimStack) classIneligible(class string) bool {
	eligibility := s.ctx.Eligibility()
	return eligibility.JobStatus(class) == EvalComputedClassIneligible ||
		eligibility.TaskGroupStatus(s.tg.Name, class) == EvalComputedClassIneligible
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
		if scorer != binPackScorerName {
			sum += p.Parts[scorer]
		}
	}
	return sum
}
