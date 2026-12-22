// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"slices"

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

// placementSimBase is the state without any move. It remembers the allocations that
// the colocate and separate rules select: the checks of a simulation ask for the
// same ones again and again, and the look for them goes through a namespace.
type placementSimBase struct {
	PlacementState
	selected map[string][]*structs.Allocation
}

func (s *placementSimBase) selectedAllocs(namespace string, rule *structs.AllocAffinity) ([]*structs.Allocation, error) {
	key := fmt.Sprintf("%q %q", namespace, rule.Selector)
	if allocs, ok := s.selected[key]; ok {
		return allocs, nil
	}
	live, err := liveAllocs(s.PlacementState, namespace)
	if err != nil {
		return nil, err
	}
	s.selected[key] = selectAllocs(live, rule)
	return s.selected[key], nil
}

// placementSimState is a state with the simulated moves on top. A moved
// allocation keeps its ID and is seen on its new node only, as if its
// replacement ran and the allocation it replaces was gone. An allocation the
// simulation placed for a group is seen like a moved one, under an ID of its
// own. A vacated allocation is seen on no node and not among those of its job.
//
// The moves are not in the plan of a check, because the scheduler tells the
// allocations of a plan apart by the name of their group and not by their job.
// The CSI volumes of a node do not see them, as in the scheduler with its plan.
type placementSimState struct {
	PlacementState

	// moved are the allocations at their new node, in the order they moved.
	moved []*structs.Allocation

	// movedByID indexes moved. It has a nil for a vacated allocation.
	movedByID map[string]*structs.Allocation

	// changes counts the calls of move and vacate.
	changes int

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
	s.changes++
}

// vacate takes the allocations out of the state, also those that moved.
func (s *placementSimState) vacate(allocIDs ...string) {
	if len(allocIDs) == 0 {
		return
	}
	if s.movedByID == nil {
		s.movedByID = make(map[string]*structs.Allocation)
	}
	for _, id := range allocIDs {
		s.movedByID[id] = nil
	}
	s.moved = slices.DeleteFunc(s.moved, func(a *structs.Allocation) bool {
		return slices.Contains(allocIDs, a.ID)
	})
	s.changes++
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

// AllocsByNamespace returns the allocations of the namespace after the moves.
func (s *placementSimState) AllocsByNamespace(ws memdb.WatchSet, namespace string) (memdb.ResultIterator, error) {
	iter, err := s.PlacementState.AllocsByNamespace(ws, namespace)
	if err != nil {
		return nil, err
	}
	var stored []*structs.Allocation
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		stored = append(stored, raw.(*structs.Allocation))
	}
	out := state.NewSliceIterator()
	for _, alloc := range s.overlay(stored, func(a *structs.Allocation) bool { return a.Namespace == namespace }) {
		out.Add(alloc)
	}
	return out, nil
}

// selectedAllocs returns the allocations that a colocate or separate rule selects,
// after the moves.
func (s *placementSimState) selectedAllocs(namespace string, rule *structs.AllocAffinity) ([]*structs.Allocation, error) {
	var stored []*structs.Allocation
	var err error
	if base, ok := s.PlacementState.(selectedAllocsReader); ok {
		stored, err = base.selectedAllocs(namespace, rule)
	} else if stored, err = liveAllocs(s.PlacementState, namespace); err == nil {
		stored = selectAllocs(stored, rule)
	}
	if err != nil {
		return nil, err
	}
	return s.overlay(stored, func(a *structs.Allocation) bool {
		return a.Namespace == namespace && !a.TerminalStatus() && ruleSelects(rule, a.Job, a.TaskGroup)
	}), nil
}

// AllocByID returns the allocation, at its new node if it moved. A vacated one
// is returned as it is stored: its claims on volumes are still there, and the
// check of them asks whose they are.
func (s *placementSimState) AllocByID(ws memdb.WatchSet, allocID string) (*structs.Allocation, error) {
	if alloc := s.movedByID[allocID]; alloc != nil {
		return alloc, nil
	}
	return s.PlacementState.AllocByID(ws, allocID)
}

// QuotaUsageByName returns the usage of the quota after the moves: with the
// allocations placed for a group, and with what a moved one needs more than
// before. What a move frees does not count: the real moves have another order,
// and it may come too late. A vacated allocation keeps its usage, since it runs
// elsewhere in the end.
func (s *placementSimState) QuotaUsageByName(ws memdb.WatchSet, name string) (*structs.QuotaUsage, error) {
	usage, err := s.PlacementState.QuotaUsageByName(ws, name)
	if err != nil || usage == nil {
		return usage, err
	}

	var delta structs.QuotaResources
	for _, alloc := range s.moved {
		ns, err := s.NamespaceByName(ws, alloc.Namespace)
		if err != nil {
			return nil, err
		}
		if ns == nil || ns.Quota != name {
			continue
		}
		stored, err := s.PlacementState.AllocByID(ws, alloc.ID)
		if err != nil {
			return nil, err
		}
		delta = delta.Add(quotaGrowth(structs.AllocQuotaResources(stored), structs.AllocQuotaResources(alloc)))
	}
	if delta.IsZero() {
		return usage, nil
	}

	usage = usage.Copy()
	if entry := usage.RegionUsage(s.Config().Region); entry != nil {
		entry.SetUsageResources(entry.UsageResources().Add(delta))
	}
	return usage, nil
}

// quotaGrowth returns what after needs more than before, by dimension.
func quotaGrowth(before, after structs.QuotaResources) structs.QuotaResources {
	growth := after.Sub(before)
	growth.CPU = max(growth.CPU, 0)
	growth.MemoryMB = max(growth.MemoryMB, 0)
	growth.MemoryMaxMB = max(growth.MemoryMaxMB, 0)
	growth.Allocations = max(growth.Allocations, 0)
	return growth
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
