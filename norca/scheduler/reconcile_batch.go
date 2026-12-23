// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// settleBatch takes the names out of a group of a batch job whose work is done
// (structs.SettleBatch). It returns the allocations that keep the places of these names,
// which nothing below replaces or stops for another allocation of the name, and the ones
// of the other names. What else has a name whose work is done is stopped: it would do the
// work once more.
func (a *allocReconciler) settleBatch(all allocSet, desiredChanges *structs.DesiredUpdates) (done, rest allocSet) {
	done, double := structs.SettleBatch(a.job, all)
	live := filterByServerTerminal(double).difference(filterByRanSuccessfully(double))
	live, _ = a.filterOldTerminalAllocs(live)
	before := len(a.result.stop)
	desiredChanges.Stop += a.filterAndStopAll(live)
	a.sayReconnected(done, a.result.stop[before:])
	desiredChanges.Ignore += uint64(len(double) - len(live))
	return done, all.difference(done, double)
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

// endedAbove returns the allocations of untainted that ended with an index above the count
// and have no place in the group: one of present has it, or an index below the count that
// one of waiting had. Each index is a piece of work of its own, so none below the count
// stays without its work for one above. The others count, because they went on in the place
// of a lower index that had failed.
func (a *allocReconciler) endedAbove(count int, untainted, present, waiting allocSet) allocSet {
	ended := make(allocSet)
	for id, alloc := range untainted {
		if int(alloc.Index()) >= count && alloc.TerminalStatus() && alloc.ClientStatus != structs.AllocClientStatusFailed {
			ended[id] = alloc
		}
	}
	if len(ended) == 0 {
		return ended
	}

	present = present.difference(ended)
	present = present.difference(a.unknown(present)).union(present.filterByIndexBelow(count))
	taken := len(present) + waiting.placesBelow(count, present)
	without := make(allocSet)
	for _, alloc := range ended.nameOrder()[min(len(ended), max(0, count-taken)):] {
		without[alloc.ID] = alloc
	}
	return without
}
