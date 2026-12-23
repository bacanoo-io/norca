// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/sha256"
	"fmt"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// evalForLatePlacements returns an evaluation of the job of the plan when the plan places
// an allocation on a node that takes none any more, nil otherwise. The node changed after
// the plan was checked, so what follows from that change does not know the allocation: no
// client starts it on a node that is not ready. On an ineligible one the client would run
// it, although the node was to be empty after its drain: the allocation is marked to
// migrate, so the scheduler moves it. One of a system job stays where those that are there
// stay (staysOnIneligible). It has to be called before the plan is stored.
//
// Every server does the same: it rests on the entry and the state only.
func (n *nomadFSM) evalForLatePlacements(req *structs.ApplyPlanResultsRequest, index uint64) (*structs.Evaluation, error) {
	if req.Job == nil {
		return nil, nil
	}
	var eval *structs.Evaluation
	takes := make(map[string]bool)
	for _, alloc := range req.AllocsUpdated {
		if alloc.TerminalStatus() || takes[alloc.NodeID] {
			continue
		}
		node, err := n.state.NodeByID(nil, alloc.NodeID)
		if err != nil {
			return nil, err
		}
		ready := node != nil && node.Status == structs.NodeStatusReady
		if ready && node.SchedulingEligibility != structs.NodeSchedulingIneligible {
			takes[alloc.NodeID] = true
			continue
		}
		// An update of one that is there already is no placement
		existing, err := n.state.AllocByID(nil, alloc.ID)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			continue
		}

		if ready && staysOnIneligible(req.Job, node) {
			continue
		}
		if ready {
			alloc.DesiredTransition.Migrate = pointer.Of(true)
		}
		if eval != nil {
			continue
		}
		id := sha256.Sum256(fmt.Appendf(nil, "%s %d", req.EvalID, index))
		eval = &structs.Evaluation{
			ID:             fmt.Sprintf("%08x-%04x-%04x-%04x-%12x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16]),
			Namespace:      req.Job.Namespace,
			Priority:       req.Job.Priority,
			Type:           req.Job.Type,
			TriggeredBy:    structs.EvalTriggerNodeUpdate,
			JobID:          req.Job.ID,
			JobModifyIndex: req.Job.ModifyIndex,
			NodeID:         alloc.NodeID,
			Status:         structs.EvalStatusPending,
			CreateTime:     req.UpdatedAt,
			ModifyTime:     req.UpdatedAt,
		}
		if node != nil {
			eval.NodeModifyIndex = node.ModifyIndex
		}
	}
	return eval, nil
}

// staysOnIneligible returns whether the allocations of the job stay on a node that is
// ready and ineligible. A system job belongs to its nodes: it is not moved, so it only goes
// when a drain asks for it. A drain that ignores system jobs still waits for the end of
// those of the type sysbatch.
func staysOnIneligible(job *structs.Job, node *structs.Node) bool {
	switch job.Type {
	case structs.JobTypeSystem:
		return node.DrainStrategy == nil || node.DrainStrategy.IgnoreSystemJobs
	case structs.JobTypeSysBatch:
		return node.DrainStrategy == nil
	}
	return false
}
