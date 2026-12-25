// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"maps"
	"slices"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// In a batch job each index of a group is a piece of work of its own. So the reconciler
// goes by index, not by numbers: for each index below the count the work is done, or one
// allocation has it, or exactly one run is asked for. What happens with an index does not
// depend on any other one. A batch job has no deployment, and so no canaries, no approval gate
// and no max_parallel, which need the numbers.

// batchStates are the allocations of a group of a batch job by what became of them.
type batchStates struct {
	// settled are the names whose work is done, or was interrupted or failed and is not done
	// again.
	settled map[string]struct{}
	// here run, wait to start, or have failed and are not rescheduled now. The clients of
	// some of them are away.
	here allocSet
	// migrate are to move to another node.
	migrate allocSet
	// due have failed, or their clients are away, and are replaced now.
	due allocSet
	// later has the delays of those in here that are replaced later.
	later []*delayedRescheduleInfo
	// lost are lost now, and stopping were before; their clients may still run some of them.
	lost, stopping allocSet
	// replaced are those of lost that have a replacement.
	replaced allocSet
	// timeouts are the evaluations at the end of max_client_disconnect.
	timeouts map[string]string
}

// batchPart says which part an allocation has at its index. The lower one wins.
type batchPart int

const (
	batchRuns  batchPart = iota // it runs, or waits to start
	batchMoves                  // it runs, and is to move
	batchHolds                  // it has the index and does not run: it failed, or its client is away
	batchHeld                   // it is lost, and nothing runs in its place yet
	batchDue                    // it failed, or its client is away: it is replaced now
	batchLost                   // it is lost, or its client stopped it: a run is asked for
)

// batchHolder is the allocation that has an index of the group.
type batchHolder struct {
	alloc *structs.Allocation
	part  batchPart
}

// before returns whether h has the index and not other. One that runs comes first, of the
// newest version and then the oldest one. Then comes one that its client may still run
// (stop_after_client_disconnect): nothing else runs before that is over. Of the others the
// newest one tells what became of the index.
func (h batchHolder) before(other batchHolder) bool {
	if other.alloc == nil {
		return true
	}
	if h.part <= batchMoves || other.part <= batchMoves {
		if h.part != other.part {
			return h.part < other.part
		}
		if h.alloc.Job.Version != other.alloc.Job.Version {
			return h.alloc.Job.Version > other.alloc.Job.Version
		}
		h, other = other, h
	} else if (h.part == batchHeld) != (other.part == batchHeld) {
		return h.part == batchHeld
	}
	if h.alloc.CreateIndex != other.alloc.CreateIndex {
		return h.alloc.CreateIndex > other.alloc.CreateIndex
	}
	return h.alloc.ID > other.alloc.ID
}

// computeBatchGroup decides for each index of a group of a batch job. When interrupted work
// is not done again, nothing is placed for what stops here and may have been started: the
// index is held from then on (structs.SettleBatch).
func (a *allocReconciler) computeBatchGroup(tg *structs.TaskGroup, s batchStates, desiredChanges *structs.DesiredUpdates) {
	// Lost allocations are stopped, whatever index they have. An evaluation comes when
	// their clients do not run them any more (stop_after_client_disconnect).
	unattended := s.stopping.filterByNoFollowup(a.evalID)
	lostLater := s.lost.delayByStopAfterClientDisconnect(a.now)
	lostEvals := a.createLostLaterEvals(slices.Concat(lostLater, unattended.delayByStopAfterClientDisconnect(a.now)), tg.Name)
	a.markDelayed(unattended, structs.AllocClientStatusLost, allocLost, lostEvals)
	a.markDelayed(s.lost, structs.AllocClientStatusLost, allocLost, helper.MergeMapStringString(lostEvals, s.timeouts))
	desiredChanges.Stop += uint64(len(s.lost))

	// Find the allocation that has each index
	holders := make([]batchHolder, tg.Count)
	parts := a.batchParts(s, lostLater)
	for _, h := range parts {
		if index := int(h.alloc.Index()); index < tg.Count && h.before(holders[index]) {
			holders[index] = h
		}
	}
	holds := tg.ReschedulePolicy.HoldsInterrupted()
	if holds {
		// One of an older version has no index whose work is interrupted
		for _, h := range parts {
			if index := int(h.alloc.Index()); index < tg.Count && h.isInterruptedNow(a) && !holders[index].alloc.HasWorkOf(a.job) {
				holders[index] = h
			}
		}
	}

	// The others are not needed: those above the count, and a second one of an index. One
	// whose client is away is left until the client is back, and one that failed while the
	// index waits for a lost client: it is replaced after that.
	surplus := make(allocSet)
	for _, h := range parts {
		index := int(h.alloc.Index())
		if index < tg.Count && holders[index].alloc == h.alloc || h.part == batchHeld || h.part == batchLost {
			continue
		}
		waits := index < tg.Count && holders[index].part == batchHeld
		if waits || a.isAway(h.alloc) || h.alloc.ClientStatus == structs.AllocClientStatusComplete {
			desiredChanges.Ignore++
			continue
		}
		surplus[h.alloc.ID] = h.alloc
		delete(a.result.reconnectUpdates, h.alloc.ID)
	}
	a.markStop(surplus, "", allocNotNeeded)
	desiredChanges.Stop += uint64(len(surplus))
	a.createRescheduleLaterEvals(slices.DeleteFunc(s.later, func(later *delayedRescheduleInfo) bool {
		return surplus[later.allocID] != nil
	}), s.here, tg.Name)

	here, migrate, interrupted := make(allocSet), make(allocSet), make(allocSet)
	for index, h := range holders {
		p := allocPlaceResult{name: structs.AllocName(a.jobID, tg.Name, uint(index)), taskGroup: tg}
		if h.alloc == nil {
			if _, settled := s.settled[p.name]; settled {
				continue
			}
		} else {
			if holds && h.isInterruptedNow(a) {
				desiredChanges.Interrupted++
				if h.part == batchMoves {
					interrupted[h.alloc.ID] = h.alloc
				}
				continue
			}
			if holds && h.part == batchDue && a.isAway(h.alloc) && h.alloc.HasWorkOf(a.job) {
				// Its client may still do the work
				h.part = batchHolds
			}
			switch h.part {
			case batchRuns, batchHolds:
				here[h.alloc.ID] = h.alloc
				continue
			case batchMoves:
				migrate[h.alloc.ID] = h.alloc
				continue
			case batchHeld:
				continue
			case batchDue:
				p.reschedule = true
				if !a.isAway(h.alloc) {
					a.markStop(allocSet{h.alloc.ID: h.alloc}, "", allocRescheduled)
					desiredChanges.Stop++
				}
			case batchLost:
				p.lost = true
				if h.alloc.StoppedByClient() {
					a.markStop(allocSet{h.alloc.ID: h.alloc}, "", allocStoppedByClient)
					desiredChanges.Stop++
				}
			}
			p.previousAlloc, p.minJobVersion = h.alloc, h.alloc.Job.Version
		}
		a.result.place = append(a.result.place, p)
		desiredChanges.Place++
	}

	a.markStop(interrupted, "", allocInterrupted)
	desiredChanges.Stop += uint64(len(interrupted))

	ignore, inplace, destructive := a.computeUpdates(tg, here)
	if holds {
		// It has the tasks of the job, so only its node is not one for the group any more. A
		// stop would end the work, or do it twice: it goes on where it is.
		maps.DeleteFunc(destructive, func(id string, alloc *structs.Allocation) bool {
			stays := alloc.HasWorkOf(a.job)
			if stays {
				ignore[id] = alloc
			}
			return stays
		})
	}
	desiredChanges.Ignore += uint64(len(ignore))
	desiredChanges.InPlaceUpdate += uint64(len(inplace))
	a.computeDestructiveUpdates(destructive.nameOrder(), len(destructive), desiredChanges, tg)
	a.computeMigrations(desiredChanges, migrate, tg, false, -1)

	// Each placement has its index already: the scheduler gives it no other name.
	a.result.taskGroupAllocNameIndexes[tg.Name] = newAllocNameIndex(a.jobID, tg.Name, tg.Count, nil)
}

// sayAgain notes for each allocation that is asked for in a group of a batch job why the work
// is done once more, when the newest one with its name was started. all are the allocations of
// the group, and lost are those that are lost now.
func (a *allocReconciler) sayAgain(tg *structs.TaskGroup, all, lost allocSet, desiredChanges *structs.DesiredUpdates) {
	earlier := make(map[string]*structs.Allocation)
	ask := func(name string, group *structs.TaskGroup) {
		if group.Name == tg.Name {
			earlier[name] = nil
		}
	}
	for _, p := range a.result.place {
		ask(p.name, p.taskGroup)
	}
	for _, u := range a.result.destructiveUpdate {
		ask(u.placeName, u.placeTaskGroup)
	}
	if len(earlier) == 0 {
		return
	}
	for _, alloc := range all {
		best, asked := earlier[alloc.Name]
		if asked && alloc.MayHaveStarted() && (best == nil || best.CreateIndex < alloc.CreateIndex ||
			best.CreateIndex == alloc.CreateIndex && best.ID < alloc.ID) {
			earlier[alloc.Name] = alloc
		}
	}
	for name, alloc := range earlier {
		if alloc == nil {
			continue
		}
		if a.result.again == nil {
			a.result.again = make(map[string]string)
		}
		_, isLost := lost[alloc.ID]
		desiredChanges.Rerun++
		a.result.again[name] = fmt.Sprintf("runs again, allocation %.8s %s", alloc.ID, a.whyAgain(alloc, isLost))
	}
}

// whyAgain says what became of the allocation whose work is done once more.
func (a *allocReconciler) whyAgain(alloc *structs.Allocation, lost bool) string {
	switch {
	case alloc.Job.CreateIndex < a.job.CreateIndex:
		return "is of a job with the same ID that was purged"
	case !alloc.HasWorkOf(a.job) && structs.SameWork(alloc.Job, a.job, alloc.TaskGroup):
		return fmt.Sprintf("is of an older version, and an operator asked for all work again in version %d", a.job.Version)
	case !alloc.HasWorkOf(a.job):
		return fmt.Sprintf("had other work than version %d of the job", a.job.Version)
	case alloc.DesiredTransition.ShouldForceReschedule():
		return "failed or was interrupted, and an operator asked for the work"
	case alloc.DesiredStatus == structs.AllocDesiredStatusEvict:
		return "was preempted"
	case lost || alloc.ClientStatus == structs.AllocClientStatusLost:
		return "was lost with its node"
	case a.isAway(alloc):
		return "is on a node that does not answer"
	case alloc.StoppedByClient():
		return "was stopped by its client"
	case alloc.ClientStatus == structs.AllocClientStatusFailed:
		return "failed"
	}
	return "was stopped before its end"
}

// isInterruptedNow returns whether the allocation has the work of the job, may have been
// started, and is lost or has to stop now. An operator can ask for the work all the same.
func (h batchHolder) isInterruptedNow(a *allocReconciler) bool {
	return (h.part == batchMoves || h.part == batchLost) && h.alloc.HasWorkOf(a.job) &&
		h.alloc.MayHaveStarted() && !h.alloc.DesiredTransition.ShouldForceReschedule()
}

// batchParts returns the allocations that can have an index, by name order. lostLater has the
// lost ones that their clients may still run.
func (a *allocReconciler) batchParts(s batchStates, lostLater []*delayedRescheduleInfo) []batchHolder {
	var parts []batchHolder
	add := func(set allocSet, part func(*structs.Allocation) batchPart) {
		for _, alloc := range set.nameOrder() {
			parts = append(parts, batchHolder{alloc, part(alloc)})
		}
	}
	held := maps.Clone(s.stopping)
	for _, later := range lostLater {
		held[later.allocID] = later.alloc
	}
	always := func(part batchPart) func(*structs.Allocation) batchPart {
		return func(*structs.Allocation) batchPart { return part }
	}
	add(s.here, func(alloc *structs.Allocation) batchPart {
		switch {
		case alloc.StoppedByClient():
			return batchLost
		case alloc.TerminalStatus() || a.isAway(alloc):
			return batchHolds
		}
		return batchRuns
	})
	add(s.migrate, always(batchMoves))
	add(s.due, always(batchDue))
	add(held.difference(s.replaced), always(batchHeld))
	add(s.lost.difference(held, s.replaced), always(batchLost))
	return parts
}

// isAway returns whether the client of the allocation is away, or goes with this plan.
func (a *allocReconciler) isAway(alloc *structs.Allocation) bool {
	return alloc.ClientStatus == structs.AllocClientStatusUnknown || a.result.disconnectUpdates[alloc.ID] != nil
}

// settleBatch takes the names out of a group of a batch job whose work is done, or was
// interrupted or failed and is not done again (structs.SettleBatch). It returns these names, for which
// nothing below places anything, and the allocations of the other names. What else has a
// name whose work is done is stopped: it would do the work once more.
func (a *allocReconciler) settleBatch(all allocSet, desiredChanges *structs.DesiredUpdates) (settled map[string]struct{}, rest allocSet) {
	work := structs.SettleBatch(a.job, all)
	double, interrupted := allocSet(work.Double), allocSet(work.Interrupted)
	held := allocSet(work.Held())
	live := filterByServerTerminal(double).difference(filterByRanSuccessfully(double))
	live, _ = a.filterOldTerminalAllocs(live)
	before := len(a.result.stop)
	desiredChanges.Stop += a.filterAndStopAll(live)
	a.sayReconnected(work.Done, a.result.stop[before:])

	// What the client stopped by itself is marked, so that one sees what became of it
	unmarked := filterByServerTerminal(interrupted)
	a.markStop(unmarked, "", allocInterrupted)
	desiredChanges.Stop += uint64(len(unmarked))
	desiredChanges.Interrupted += uint64(len(interrupted))
	desiredChanges.Failed += uint64(len(work.Failed))
	desiredChanges.Done += uint64(len(work.Done))

	desiredChanges.Ignore += uint64(len(double) - len(live) + len(work.Done) + len(held) - len(unmarked))
	return allocSet(work.Done).union(held).nameSet(), all.difference(work.Done, double, held)
}

// sayReconnected gives the stops of the names whose work an allocation did while its client
// was away the text for it. The web UI knows by it why the replacement went.
func (a *allocReconciler) sayReconnected(done allocSet, stops []allocStopResult) {
	back := make(map[string]bool)
	for _, alloc := range done {
		back[alloc.Name] = alloc.NeedsToReconnect()
	}
	for i := range stops {
		if back[stops[i].alloc.Name] {
			stops[i].statusDescription = allocReconnected
		}
	}
}

// filterByRanSuccessfully returns the allocations of the set that did their work.
func filterByRanSuccessfully(allocs allocSet) allocSet {
	ran := make(allocSet)
	for id, alloc := range allocs {
		if alloc.RanSuccessfully() {
			ran[id] = alloc
		}
	}
	return ran
}
