// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// maxFullRetries is how many placements of a plan may fail on all nodes after
// one of their kind did. Looking at all nodes in vain is the most expensive
// thing a placement can do; after so many of them the others are tried only on
// the nodes where the plan made room. The updates have their own number, so that
// they leave the new allocations theirs.
const maxFullRetries = 5

// maxVolumeRetries is the same for the allocations of groups with a volume for each of
// them. The others say little about one, so more of them are tried.
const maxVolumeRetries = 50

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
	if colocate, separate := job.NeighbourRules(tg); len(colocate)+len(separate) > 0 {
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

	// ofVolumes holds the groups in which a volume, or another rule, kept an
	// allocation with a volume of its own from a node, and volumeRetries counts those
	// that failed on all nodes after one of their group had failed so.
	ofVolumes     map[string]bool
	volumeRetries int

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
	all := !failed
	switch needed := f.needsAllNodes(kind, soft, p, moreThanNode); {
	case needed && failed:
		all = f.retries < maxFullRetries
	case needed:
		all = f.volumeRetries < maxVolumeRetries
	}
	if all {
		return nil, true
	}

	stops := stopsRunning(p)
	nodes := slices.Clone(f.freed[failure.freed:])
	if stops {
		nodes = append(nodes, p.PreviousAllocation().NodeID)
	}
	slices.Sort(nodes)
	return slices.Compact(nodes), len(nodes) > 0
}

// needsAllNodes returns whether p may succeed on any node although one of its kind
// failed, or one of its group with another volume. The arguments are those of nodesToTry.
func (f *placementFailures) needsAllNodes(kind placementKind, soft bool, p placementResult, moreThanNode bool) bool {
	failure, failed := f.lastFailure(kind, soft)
	if !failed {
		return kind.name != "" && f.ofVolumes[kind.group]
	}
	return moreThanNode && failure.filtered && (stopsRunning(p) || failure.stopped || failure.placed != f.placed)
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
	switch {
	case failed && full:
		f.retries++
	case full && kind.name != "" && f.ofVolumes[kind.group]:
		f.volumeRetries++
	}
	// Of the nodes on which it was not tried only that last failure knows something
	filtered = filtered || !full && (!failed || last.filtered)
	if !filtered {
		kind.name = "" // no node has room, whatever the volume
	} else if kind.name != "" {
		if f.ofVolumes == nil {
			f.ofVolumes = make(map[string]bool)
		}
		f.ofVolumes[kind.group] = true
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

// inTurn returns the placements that need a look at all nodes although one of their kind
// failed, in the order in which they are tried after all others. Only maxFullRetries of
// them may fail, or maxVolumeRetries with a volume for each. When there are more, the order is another one in each evaluation: always
// the same ones would use up the tries, and one behind them that fits would wait for good.
func (s *GenericScheduler) inTurn(later []placementResult) ([]placementResult, error) {
	if len(later) <= maxFullRetries {
		return later, nil
	}
	index, err := s.state.LatestIndex()
	if err != nil {
		return nil, fmt.Errorf("failed to get the index of the state: %w", err)
	}
	// As in shuffleNodes. An evaluation that was blocked has its ID still, but the
	// state has changed since.
	id := []byte(s.eval.ID)
	r := rand.New(rand.NewSource(int64(binary.BigEndian.Uint64(id[len(id)-8:]) ^ index)))
	r.Shuffle(len(later), func(i, j int) { later[i], later[j] = later[j], later[i] })
	return later, nil
}

// updatesLeft holds the updates of each group that are not in the plan.
type updatesLeft struct {
	// others wait for a place in max_parallel, in their order.
	others map[string][]allocDestructiveResult

	// places is how many places of max_parallel are free, because the updates that
	// were to take them found no node, or are tried later, and no other one is left.
	places map[string]int
}

// instead returns the update that is tried in place of p, which found no node or is tried
// later. It returns nothing if p is no update, or no other one is left.
func (u *updatesLeft) instead(p placementResult) []placementResult {
	update, ok := p.(allocDestructiveResult)
	if !ok {
		return nil
	}
	group := update.placeTaskGroup.Name
	others := u.others[group]
	if len(others) == 0 {
		if u.places == nil {
			u.places = make(map[string]int)
		}
		u.places[group]++
		return nil
	}
	u.others[group] = others[1:]
	return []placementResult{others[0]}
}

// takePlace takes a place of max_parallel for p, if it is an update.
func (u *updatesLeft) takePlace(p placementResult) {
	if update, ok := p.(allocDestructiveResult); ok {
		u.places[update.placeTaskGroup.Name]--
	}
}

// hasPlace returns whether p may be placed: an update needs a place in max_parallel.
func (u *updatesLeft) hasPlace(p placementResult) bool {
	update, ok := p.(allocDestructiveResult)
	return !ok || u.places[update.placeTaskGroup.Name] > 0
}

// volumeUnusable returns whether the allocation has a volume of its own that it can use on
// no node: one that does not exist, that is in use or takes no work, or that none of the
// nodes has or has a healthy plugin for. The answer needs no look at each node, and a
// group can have many of them.
func (s *GenericScheduler) volumeUnusable(tg *structs.TaskGroup, name string, nodes []*structs.Node) (bool, error) {
	for _, volume := range tg.Volumes {
		if !volume.PerAlloc {
			continue
		}
		source := volume.Source + structs.AllocSuffix(name)
		switch volume.Type {
		case structs.VolumeTypeCSI:
			stored, err := s.state.CSIVolumeByID(nil, s.job.Namespace, source)
			if err != nil {
				return false, fmt.Errorf("failed to look up the volume %q: %w", source, err)
			}
			if stored == nil || csiVolumeReason(s.state, stored, volume, s.job.Namespace, s.job.ID) != "" {
				return true, nil
			}
			if s.csiPlugins == nil {
				s.csiPlugins = make(map[string]bool)
				for _, node := range nodes {
					for id, plugin := range node.CSINodePlugins {
						if plugin.Healthy {
							s.csiPlugins[id] = true
						}
					}
				}
			}
			if !s.csiPlugins[stored.PluginID] {
				return true, nil
			}
		case structs.VolumeTypeHost:
			if s.hostVolumes == nil {
				s.hostVolumes = make(map[string]bool)
				for _, node := range nodes {
					for source := range node.HostVolumes {
						s.hostVolumes[source] = true
					}
				}
			}
			if !s.hostVolumes[source] {
				return true, nil
			}
		}
	}
	return false, nil
}
