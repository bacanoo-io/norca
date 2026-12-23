// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/sha256"
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// evalForLostPlacements returns an evaluation of the job of the plan when the plan
// places an allocation on a node that is not ready any more, nil otherwise. The node
// changed after the plan was checked: the evaluations of that change do not know the
// allocation, and no client starts it. It has to be called before the plan is stored.
//
// Every server makes the same evaluation: it rests on the entry and the state only.
func (n *nomadFSM) evalForLostPlacements(req *structs.ApplyPlanResultsRequest, index uint64) (*structs.Evaluation, error) {
	if req.Job == nil {
		return nil, nil
	}
	ready := make(map[string]bool)
	for _, alloc := range req.AllocsUpdated {
		if alloc.TerminalStatus() || ready[alloc.NodeID] {
			continue
		}
		node, err := n.state.NodeByID(nil, alloc.NodeID)
		if err != nil {
			return nil, err
		}
		if node != nil && node.Status == structs.NodeStatusReady {
			ready[alloc.NodeID] = true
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

		id := sha256.Sum256(fmt.Appendf(nil, "%s %d", req.EvalID, index))
		eval := &structs.Evaluation{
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
		return eval, nil
	}
	return nil, nil
}
