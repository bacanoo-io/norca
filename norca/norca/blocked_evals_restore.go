// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// missedWaits finds what happened to the things that restored evaluations wait for
// while no tracker was on. A tracker does not know what happened before it was on, so
// without this a wake-up around a change of the leader is lost. An evaluation that is
// older than the last change is tried once more when it blocks.
//
// The state does not always tell what changed: a volume that changed may have no free
// claim, and a new configuration may allow what the one before allowed. Such an
// evaluation is tried for nothing, once.
type missedWaits struct {
	state   *state.StateStore
	tracker *BlockedEvals

	// namespaces has the changes of the allocations of the namespaces that an
	// evaluation waits for. They are collected when the first one asks.
	namespaces map[string]*missedAllocs
}

// missedAllocs is what the allocations of a namespace tell about the changes that wake
// evaluations with a colocate or a separate rule.
type missedAllocs struct {
	// placed is the index of the last plan that placed or updated one that runs.
	placed uint64

	// updated is the index of the last update in place. The allocation does not have
	// the meta any more that a rule selected it by.
	updated uint64

	// ended has the allocations that ended, those of one group of a version of a job
	// together.
	ended map[missedGroup]*missedEnd
}

type missedGroup struct {
	jobID, group   string
	jobModifyIndex uint64
}

type missedEnd struct {
	index uint64   // of the last change of one of them
	pairs []string // of their meta, for AllocAffinitySelectorMatches
}

func newMissedWaits(state *state.StateStore, tracker *BlockedEvals) *missedWaits {
	return &missedWaits{state: state, tracker: tracker, namespaces: make(map[string]*missedAllocs)}
}

// note tells the tracker what happened that the evaluation waits for. It has to be
// called before the evaluation blocks.
func (m *missedWaits) note(eval *structs.Evaluation) error {
	for _, wait := range blockedWaits(eval) {
		index, err := m.lastChange(wait, eval.SnapshotIndex)
		if err != nil {
			return fmt.Errorf("looking up the last change of the %s %q failed: %w", wait.kind, wait.name, err)
		}
		if index > eval.SnapshotIndex {
			m.tracker.noteWait(wait, index)
		}
	}
	return nil
}

// lastChange returns an index after the given one at which the thing happened, or a
// lower one when it did not happen since.
func (m *missedWaits) lastChange(wait blockedWait, after uint64) (uint64, error) {
	switch wait.kind {
	case blockedWaitVolume:
		vol, err := m.state.CSIVolumeByID(nil, wait.scope, wait.name)
		if err != nil || vol == nil {
			return 0, err
		}
		return vol.ModifyIndex, nil

	case blockedWaitVolumes:
		iter, err := m.state.CSIVolumesByIDPrefix(nil, wait.scope, wait.name+"[")
		if err != nil {
			return 0, err
		}
		var last uint64
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			vol := raw.(*structs.CSIVolume)
			if source, ok := perAllocSource(vol.ID); ok && source == wait.name {
				last = max(last, vol.ModifyIndex)
			}
		}
		return last, nil

	case blockedWaitPreemption:
		index, config, err := m.state.SchedulerConfig()
		if err != nil || config == nil || !preemptionEnabled(config, wait.name) {
			return 0, err
		}
		return index, nil

	case blockedWaitMemoryMax:
		return m.oversubscriptionEnded()

	case blockedWaitColocate:
		allocs, err := m.allocs(wait.scope)
		if err != nil {
			return 0, err
		}
		return allocs.placed, nil

	case blockedWaitSeparate:
		allocs, err := m.allocs(wait.scope)
		if err != nil {
			return 0, err
		}
		return allocs.updated, nil

	case blockedWaitSeparateRule:
		allocs, err := m.allocs(wait.scope)
		if err != nil {
			return 0, err
		}
		for _, end := range allocs.ended {
			if end.index > after && structs.AllocAffinitySelectorMatches(wait.name, end.pairs) {
				return end.index, nil
			}
		}
	}
	return 0, nil
}

// oversubscriptionEnded returns the index of the last change after which a node pool has
// no memory oversubscription.
func (m *missedWaits) oversubscriptionEnded() (uint64, error) {
	index, config, err := m.state.SchedulerConfig()
	if err != nil || config == nil {
		return 0, err
	}
	iter, err := m.state.NodePools(nil, state.SortDefault)
	if err != nil {
		return 0, err
	}
	var last uint64
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		if pool := raw.(*structs.NodePool); !structs.MemoryOversubscriptionEnabled(config, pool) {
			last = max(last, index, pool.ModifyIndex)
		}
	}
	return last, nil
}

// allocs returns the changes of the allocations of the namespace. It reads them once,
// however many evaluations wait.
func (m *missedWaits) allocs(namespace string) (*missedAllocs, error) {
	if out := m.namespaces[namespace]; out != nil {
		return out, nil
	}
	iter, err := m.state.AllocsByNamespace(nil, namespace)
	if err != nil {
		return nil, err
	}
	out := &missedAllocs{ended: make(map[missedGroup]*missedEnd)}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		alloc := raw.(*structs.Allocation)
		var tg *structs.TaskGroup
		if alloc.Job != nil {
			tg = alloc.Job.LookupTaskGroup(alloc.TaskGroup)
		}
		switch {
		case !alloc.TerminalStatus():
			out.placed = max(out.placed, alloc.AllocModifyIndex)
			if alloc.Job != nil && alloc.CreateIndex < alloc.Job.JobModifyIndex {
				out.updated = max(out.updated, alloc.AllocModifyIndex)
			}
		case tg == nil:
			// Nobody knows which rules selected it: it counts for all of them.
			out.updated = max(out.updated, alloc.ModifyIndex)
		default:
			key := missedGroup{alloc.JobID, alloc.TaskGroup, alloc.Job.JobModifyIndex}
			end := out.ended[key]
			if end == nil {
				end = &missedEnd{pairs: structs.AllocAffinityPairs(alloc.Job.Meta, tg.Meta)}
				out.ended[key] = end
			}
			end.index = max(end.index, alloc.ModifyIndex)
		}
	}
	m.namespaces[namespace] = out
	return out, nil
}
