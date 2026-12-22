// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// AllocAffinityChecker checks plans against the required colocate and separate
// rules on one state. It looks once for the running allocations that a rule
// selects, for all the versions of the job in a plan and for all the plans it is
// asked about.
type AllocAffinityChecker struct {
	state     State
	logger    log.Logger
	selection *selectedAllocsCache
}

// NewAllocAffinityChecker returns a checker for the state, which must not change
// while the checker is in use.
func NewAllocAffinityChecker(state State, logger log.Logger) *AllocAffinityChecker {
	return &AllocAffinityChecker{state: state, logger: logger, selection: newSelectedAllocsCache(state)}
}

// Violations returns the placements of a plan that a required colocate or
// separate rule of their task group does not allow on the state, one line each
// (review finding SCH-6).
//
// The rules are between jobs, and the scheduler checks them on the snapshot
// of its evaluation: two evaluations of jobs that separate each other, run in
// parallel, both see the other's domain empty. The plan applier calls this on
// the state that holds every plan applied before, as it checks the quota.
//
// A rule holds at the moment of the placement. So the plan is built again step
// by step, in the order the scheduler made it, and each placement is asked for
// with the stops, preemptions and placements before it, by the same code: on the
// state of the scheduler no plan of it is refused.
func (c *AllocAffinityChecker) Violations(plan *structs.Plan) ([]string, error) {
	if plan == nil || plan.Job == nil || !planRequiresAllocAffinity(plan) {
		return nil, nil
	}

	made := &structs.Plan{
		Job:             plan.Job,
		NodeUpdate:      make(map[string][]*structs.Allocation, len(plan.NodeUpdate)),
		NodePreemptions: make(map[string][]*structs.Allocation, len(plan.NodePreemptions)),
		NodeAllocation:  make(map[string][]*structs.Allocation, len(plan.NodeAllocation)),
	}
	ctx := NewEvalContext(nil, c.state, made, c.logger)

	// A placement can be of an earlier version of the job, with other rules
	versions := planJobs(plan)
	trackers := make(map[uint64]*allocAffinityTracker, 1)
	trackerOf := func(alloc *structs.Allocation) *allocAffinityTracker {
		job := plan.Job
		if alloc.Job != nil {
			job = alloc.Job
		}
		tracker, ok := trackers[job.Version]
		if !ok {
			tracker = newAllocAffinityTracker(ctx)
			tracker.versions = versions
			tracker.selection = c.selection
			tracker.SetJob(job)
			trackers[job.Version] = tracker
		}
		return tracker
	}

	var out []string
	for _, step := range planSteps(plan) {
		switch step.kind {
		case planStop:
			made.NodeUpdate[step.nodeID] = append(made.NodeUpdate[step.nodeID], step.alloc)
			continue
		case planPreemption:
			made.NodePreemptions[step.nodeID] = append(made.NodePreemptions[step.nodeID], step.alloc)
			continue
		}
		node, err := c.state.NodeByID(nil, step.nodeID)
		if err != nil {
			return nil, err
		}
		if node != nil {
			reason, err := allocAffinityRefusal(c.state, trackerOf(step.alloc), node, step.alloc)
			if err != nil {
				return nil, err
			}
			if reason != "" {
				out = append(out, fmt.Sprintf("%s on node %s: %s", step.alloc.Name, step.nodeID, reason))
			}
		}
		made.NodeAllocation[step.nodeID] = append(made.NodeAllocation[step.nodeID], step.alloc)
	}
	return out, nil
}

// planStep is one allocation that a plan stops, preempts or places.
type planStep struct {
	kind   planStepKind
	nodeID string
	alloc  *structs.Allocation
}

type planStepKind int

const (
	planStop planStepKind = iota
	planPreemption
	planPlacement
)

// planSteps returns the steps of a plan in the order in which the scheduler
// made them (Plan.Steps). Those that Plan.Steps does not name come last: the
// stops, the preemptions, then the placements, by node.
func planSteps(plan *structs.Plan) []planStep {
	position := make(map[string]int, len(plan.Steps))
	for i, id := range plan.Steps {
		position[id] = i
	}
	var steps []planStep
	add := func(kind planStepKind, byNode map[string][]*structs.Allocation) {
		for _, nodeID := range slices.Sorted(maps.Keys(byNode)) {
			for _, alloc := range byNode[nodeID] {
				if alloc == nil {
					continue
				}
				if _, ok := position[alloc.ID]; !ok {
					position[alloc.ID] = len(plan.Steps)
				}
				steps = append(steps, planStep{kind: kind, nodeID: nodeID, alloc: alloc})
			}
		}
	}
	add(planStop, plan.NodeUpdate)
	add(planPreemption, plan.NodePreemptions)
	add(planPlacement, plan.NodeAllocation)
	slices.SortStableFunc(steps, func(a, b planStep) int {
		return cmp.Compare(position[a.alloc.ID], position[b.alloc.ID])
	})
	return steps
}

// allocAffinityRefusal returns why a required rule does not allow a new
// placement on the node, "" when it does or when the allocation is not new
// (an in-place update stays where it is).
func allocAffinityRefusal(state State, tracker *allocAffinityTracker,
	node *structs.Node, alloc *structs.Allocation) (string, error) {
	existing, err := state.AllocByID(nil, alloc.ID)
	if err != nil || existing != nil {
		return "", err
	}
	tg := tracker.job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil || !tg.HasAllocAffinities() {
		return "", nil
	}
	tracker.SetTaskGroup(tg)
	if !tracker.hasRequired() {
		return "", nil
	}
	if ok, reason := tracker.satisfiesRequired(node); !ok {
		return reason, nil
	}
	return "", nil
}

// planRequiresAllocAffinity reports whether a placement of the plan is of a job
// with a required colocate or separate rule.
func planRequiresAllocAffinity(plan *structs.Plan) bool {
	if len(plan.NodeAllocation) == 0 {
		return false
	}
	if requiresAllocAffinity(plan.Job) {
		return true
	}
	for _, allocs := range plan.NodeAllocation {
		for _, alloc := range allocs {
			if alloc != nil && alloc.Job != nil && alloc.Job != plan.Job && requiresAllocAffinity(alloc.Job) {
				return true
			}
		}
	}
	return false
}

// requiresAllocAffinity reports whether a task group of the job has a required
// colocate or separate rule.
func requiresAllocAffinity(job *structs.Job) bool {
	for _, tg := range job.TaskGroups {
		for _, rules := range [][]*structs.AllocAffinity{tg.Colocate, tg.Separate} {
			for _, r := range rules {
				if r != nil && r.Required {
					return true
				}
			}
		}
	}
	return false
}
