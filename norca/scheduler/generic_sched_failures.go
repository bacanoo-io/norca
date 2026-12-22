// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// maxFullRetries is how many placements of a plan may fail on all nodes after
// one of their kind did. Looking at all nodes in vain is the most expensive
// thing a placement can do; after so many of them the others are tried only on
// the nodes where the plan made room.
const maxFullRetries = 5

// placementKind is a kind of placement: those of a kind ask the same of a node.
type placementKind struct {
	group   string
	version uint64 // the version of the job that is placed
	hint    string // the migrate hint, "" for none

	// name is the name of the allocation in a group with a volume for each of
	// them, else "": each asks for another volume.
	name string
}

// volumeName returns the name of the allocation for its placementKind.
func volumeName(tg *structs.TaskGroup, name string) string {
	for _, volume := range tg.Volumes {
		if volume.PerAlloc {
			return name
		}
	}
	return ""
}

// needsMoreThanNode reports whether the group has a rule that an allocation on
// another node can meet or break: then a change of the plan on one node may
// open other nodes for the group.
func needsMoreThanNode(job *structs.Job, tg *structs.TaskGroup) bool {
	if len(tg.Colocate) > 0 || len(tg.Separate) > 0 {
		return true
	}
	for _, volume := range tg.Volumes {
		if volume.Type == structs.VolumeTypeCSI {
			return true
		}
	}
	for _, constraints := range [][]*structs.Constraint{job.Constraints, tg.Constraints} {
		for _, constraint := range constraints {
			if constraint.Operand == structs.ConstraintDistinctProperty {
				return true
			}
		}
	}
	return false
}

// placementFailures keeps what the placements of a plan that found no node say
// about the ones after them. A node that had no room for a placement has none
// for another one of its kind, unless the plan made room on it since: by the
// allocation that a placement replaced, or by one that it preempted.
type placementFailures struct {
	last map[placementKind]placementFailure

	// retries counts the placements that failed on all nodes after one of
	// their kind had failed.
	retries int

	// placed counts the placements of the plan, and freed holds the nodes on
	// which they made room, in their order.
	placed int
	freed  []string
}

// placementFailure is the last failure of a kind of placement: the values of
// placed and len(freed) then, whether the placement stopped a running
// allocation, and whether a rule or the quota left out a node. When none was
// left out, each lacked room, and a change on another node does not help.
type placementFailure struct {
	placed, freed     int
	stopped, filtered bool
}

// nodesToTry returns the IDs of the nodes, in their order, on which p, a
// placement of the given kind, may succeed after the failures before it; nil
// stands for all nodes. It returns false when p would only fail again. soft
// tells whether the migrate hint of p is soft, and moreThanNode whether
// something else than the node decides, as in needsMoreThanNode.
func (f *placementFailures) nodesToTry(kind placementKind, soft bool, p placementResult, moreThanNode bool) ([]string, bool) {
	failure, failed := f.lastFailure(kind, soft)
	if !failed {
		return nil, true
	}
	stops := stopsRunning(p)
	if f.retries < maxFullRetries && moreThanNode && failure.filtered && (stops || failure.stopped || failure.placed != f.placed) {
		return nil, true
	}

	nodes := slices.Clone(f.freed[failure.freed:])
	if stops {
		nodes = append(nodes, p.PreviousAllocation().NodeID)
	}
	slices.Sort(nodes)
	return slices.Compact(nodes), len(nodes) > 0
}

// lastFailure returns the last failure that says something about a placement of
// the given kind. A failure without a migrate hint holds for every hint. A
// failure under a hint says nothing about the other nodes, so it holds only for
// the same hint, and not when that is soft: then the other nodes are tried too.
// One without a name, where every node lacked room, holds for every name.
func (f *placementFailures) lastFailure(kind placementKind, soft bool) (failure placementFailure, failed bool) {
	hints := []string{""}
	if kind.hint != "" && !soft {
		hints = append(hints, kind.hint)
	}
	for _, hint := range hints {
		for _, name := range slices.Compact([]string{"", kind.name}) {
			of := placementKind{group: kind.group, version: kind.version, hint: hint, name: name}
			if last, ok := f.last[of]; ok && (!failed || last.freed >= failure.freed) {
				failure, failed = last, true
			}
		}
	}
	return failure, failed
}

// addFailed notes that p, a placement of the given kind, found no node; full
// tells whether it was tried on all of them, and filtered whether a rule or the
// quota left out one of those it was tried on.
func (f *placementFailures) addFailed(kind placementKind, p placementResult, full, filtered bool) {
	if f.last == nil {
		f.last = make(map[placementKind]placementFailure)
	}
	last, failed := f.lastFailure(kind, false)
	if failed && full {
		f.retries++
	}
	filtered = filtered || !full && last.filtered
	if !filtered {
		kind.name = "" // no node has room, whatever the volume
	}
	f.last[kind] = placementFailure{placed: f.placed, freed: len(f.freed), stopped: stopsRunning(p), filtered: filtered}
}

// addPlaced notes that alloc is in the plan for p.
func (f *placementFailures) addPlaced(alloc *structs.Allocation, p placementResult) {
	f.placed++
	if stopsRunning(p) {
		f.freed = append(f.freed, p.PreviousAllocation().NodeID)
	}
	if len(alloc.PreemptedAllocations) > 0 {
		f.freed = append(f.freed, alloc.NodeID)
	}
}

// stopsRunning reports whether placing p stops an allocation that still has its
// room and its place among its neighbours.
func stopsRunning(p placementResult) bool {
	stops, _ := p.StopPreviousAlloc()
	return stops && !p.PreviousAllocation().ClientTerminalStatus()
}

// orderOtherUpdates puts the updates that wait for a place in max_parallel into the
// order in which they are tried for those that find no node. Only maxFullRetries of an
// evaluation are tried on all nodes. When there are more, each evaluation begins with
// another one, or it would always be the same ones that are tried.
func (s *GenericScheduler) orderOtherUpdates(updates map[string][]allocDestructiveResult) (map[string][]allocDestructiveResult, error) {
	index, err := s.state.LatestIndex()
	if err != nil {
		return nil, fmt.Errorf("failed to get the index of the state: %w", err)
	}
	ordered := make(map[string][]allocDestructiveResult, len(updates))
	for group, list := range updates {
		if len(list) > maxFullRetries {
			first := int(index % uint64(len(list)))
			list = slices.Concat(list[first:], list[:first])
		}
		ordered[group] = list
	}
	return ordered, nil
}

// updateInstead returns the update that takes the place of failed in max_parallel, or
// nothing if failed is no update or no other one is left. The one that failed runs on in
// its old version.
func (s *GenericScheduler) updateInstead(failed placementResult) []placementResult {
	update, ok := failed.(allocDestructiveResult)
	if !ok {
		return nil
	}
	group := update.placeTaskGroup.Name
	others := s.otherUpdates[group]
	if len(others) == 0 {
		return nil
	}
	s.otherUpdates[group] = others[1:]
	return []placementResult{others[0]}
}
