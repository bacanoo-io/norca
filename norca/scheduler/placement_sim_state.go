// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	memdb "github.com/hashicorp/go-memdb"
)

// PlacementState is the state a simulation reads: that of the scheduler with
// the lookups of the quota and network policy checks, spelled out so that a
// state without them does not compile. The state store and its snapshots meet it.
type PlacementState interface {
	State
	quotaStateReader
	networkPolicyStateReader
}

// The checks find the quota and network policy lookups by a type assertion on
// the state they get, and pass everything without them: the overlay must keep
// them.
var (
	_ PlacementState = (*state.StateStore)(nil)
	_ PlacementState = (*state.StateSnapshot)(nil)
	_ PlacementState = (*placementSimState)(nil)
)

// placementSimState is a state with the simulated moves on top. A moved
// allocation keeps its ID and is seen on its new node only, as if its
// replacement ran and the allocation it replaces was gone.
//
// The moves are not in the plan of a check, because the scheduler tells the
// allocations of a plan apart by the name of their group and not by their job.
// Two lookups do not see them: the CSI volumes of a node, as in the scheduler
// with its plan, and the stored usage of a quota.
type placementSimState struct {
	PlacementState

	// moved are the allocations at their new node, in the order they moved.
	moved []*structs.Allocation

	// movedByID indexes moved.
	movedByID map[string]*structs.Allocation

	// hiddenNode is a node whose allocations are not listed, "" for none.
	hiddenNode string
}

// move records alloc, an allocation at its new node.
func (s *placementSimState) move(alloc *structs.Allocation) {
	if s.movedByID == nil {
		s.movedByID = make(map[string]*structs.Allocation)
	}
	s.movedByID[alloc.ID] = alloc
	s.moved = append(s.moved, alloc)
}

// AllocsByNode returns the allocations of the node after the moves.
func (s *placementSimState) AllocsByNode(ws memdb.WatchSet, node string) ([]*structs.Allocation, error) {
	stored, err := s.PlacementState.AllocsByNode(ws, node)
	if err != nil {
		return nil, err
	}
	return s.overlay(stored, func(a *structs.Allocation) bool { return a.NodeID == node }), nil
}

// AllocsByNodeTerminal returns the allocations of the node after the moves,
// by terminal status. A moved allocation is not terminal.
func (s *placementSimState) AllocsByNodeTerminal(ws memdb.WatchSet, node string, terminal bool) ([]*structs.Allocation, error) {
	stored, err := s.PlacementState.AllocsByNodeTerminal(ws, node, terminal)
	if err != nil {
		return nil, err
	}
	return s.overlay(stored, func(a *structs.Allocation) bool { return !terminal && a.NodeID == node }), nil
}

// AllocsByJob returns the allocations of the job after the moves.
func (s *placementSimState) AllocsByJob(ws memdb.WatchSet, namespace, jobID string, all bool) ([]*structs.Allocation, error) {
	stored, err := s.PlacementState.AllocsByJob(ws, namespace, jobID, all)
	if err != nil {
		return nil, err
	}
	return s.overlay(stored, func(a *structs.Allocation) bool {
		return a.Namespace == namespace && a.JobID == jobID
	}), nil
}

// AllocByID returns the allocation, at its new node if it moved.
func (s *placementSimState) AllocByID(ws memdb.WatchSet, allocID string) (*structs.Allocation, error) {
	if alloc, ok := s.movedByID[allocID]; ok {
		return alloc, nil
	}
	return s.PlacementState.AllocByID(ws, allocID)
}

// overlay returns the stored allocations without those that moved or are
// hidden, followed by the moved ones that match. The slice is always a new
// one: the property set reorders the slice it gets.
func (s *placementSimState) overlay(stored []*structs.Allocation, match func(*structs.Allocation) bool) []*structs.Allocation {
	out := make([]*structs.Allocation, 0, len(stored)+1)
	for _, alloc := range stored {
		if _, moved := s.movedByID[alloc.ID]; moved {
			continue
		}
		if s.hiddenNode != "" && alloc.NodeID == s.hiddenNode {
			continue
		}
		out = append(out, alloc)
	}
	for _, alloc := range s.moved {
		if match(alloc) {
			out = append(out, alloc)
		}
	}
	return out
}
