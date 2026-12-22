// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// maxFullFailures is how many placements of a group may fail on all nodes in
// one plan. Looking at all nodes in vain is the most expensive thing a
// placement can do; after so many of them the others of the group are tried
// only on the nodes where the plan made room.
const maxFullFailures = 50

// placementKind is a kind of placement: those of a kind ask the same of a node.
// The volumes of a group with one for each allocation are taken for the same
// too: the group waits for the first that is missing. The rebalancer counts on
// that.
type placementKind struct {
	group   string
	version uint64 // the version of the job that is placed
	hint    string // the migrate hint, "" for none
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

	// full counts by group the placements that failed on all nodes.
	full map[string]int

	// placed counts the placements of the plan, and freed holds the nodes on
	// which they made room, in their order.
	placed int
	freed  []string
}

// placementFailure is the last failure of a kind of placement: the values of
// placed and len(freed) then, and whether the placement stopped a running
// allocation.
type placementFailure struct {
	placed, freed int
	stopped       bool
}

// nodesToTry returns the nodes on which p, a placement of the given kind, may
// succeed after the failures before it; nil stands for all nodes. It returns
// false when p would only fail again. soft tells whether the migrate hint of p
// is soft, and moreThanNode whether something else than the node decides, as in
// needsMoreThanNode.
func (f *placementFailures) nodesToTry(kind placementKind, soft bool, p placementResult, moreThanNode bool) (map[string]struct{}, bool) {
	failure, failed := f.lastFailure(kind, soft)
	stops := stopsRunning(p)
	if f.full[kind.group] < maxFullFailures {
		if !failed {
			return nil, true
		}
		if moreThanNode && (stops || failure.stopped || failure.placed != f.placed) {
			return nil, true
		}
	}

	nodes := make(map[string]struct{})
	for _, node := range f.freed[failure.freed:] {
		nodes[node] = struct{}{}
	}
	if stops {
		nodes[p.PreviousAllocation().NodeID] = struct{}{}
	}
	return nodes, len(nodes) > 0
}

// lastFailure returns the last failure that says something about a placement of
// the given kind. A failure without a migrate hint holds for every hint. A
// failure under a hint says nothing about the other nodes, so it holds only for
// the same hint, and not when that is soft: then the other nodes are tried too.
func (f *placementFailures) lastFailure(kind placementKind, soft bool) (placementFailure, bool) {
	general := kind
	general.hint = ""
	failure, failed := f.last[general]
	if kind.hint != "" && !soft {
		if hinted, ok := f.last[kind]; ok && (!failed || hinted.freed >= failure.freed) {
			return hinted, true
		}
	}
	return failure, failed
}

// addFailed notes that p, a placement of the given kind, found no node; full
// tells whether it was tried on all of them.
func (f *placementFailures) addFailed(kind placementKind, p placementResult, full bool) {
	if f.last == nil {
		f.last = make(map[placementKind]placementFailure)
		f.full = make(map[string]int)
	}
	f.last[kind] = placementFailure{placed: f.placed, freed: len(f.freed), stopped: stopsRunning(p)}
	if full {
		f.full[kind.group]++
	}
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

// onlyNodes returns a node filter that admits the given nodes, nil standing for
// all, as far as filter does, which may be nil too.
func onlyNodes(nodes map[string]struct{}, filter func(*structs.Node) bool) func(*structs.Node) bool {
	if nodes == nil {
		return filter
	}
	return func(node *structs.Node) bool {
		_, ok := nodes[node.ID]
		return ok && (filter == nil || filter(node))
	}
}
