// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

// The structs and helpers in this file are split out of reconciler.go for code
// manageability and should not be shared to the system schedulers! If you need
// something here for system/sysbatch jobs, double-check it's safe to use for
// all scheduler types before moving it into util.go

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// placementResult is an allocation that must be placed. It potentially has a
// previous allocation attached to it that should be stopped only if the
// paired placement is complete. This gives an atomic place/stop behavior to
// prevent an impossible resource ask as part of a rolling update to wipe the
// job out.
type placementResult interface {
	// TaskGroup returns the task group the placement is for
	TaskGroup() *structs.TaskGroup

	// Name returns the name of the desired allocation
	Name() string

	// Canary returns whether the placement should be a canary
	Canary() bool

	// PreviousAllocation returns the previous allocation
	PreviousAllocation() *structs.Allocation

	// IsRescheduling returns whether the placement was rescheduling a failed allocation
	IsRescheduling() bool

	// StopPreviousAlloc returns whether the previous allocation should be
	// stopped and if so the status description.
	StopPreviousAlloc() (bool, string)

	// PreviousLost is true if the previous allocation was lost.
	PreviousLost() bool

	// Hold (Norca) says what holds the current version of the job back from the place, which
	// then gets another one (place_version.go).
	Hold() versionHold

	// OutsideDeployment (Norca) is true for an allocation that a scale up
	// added to the group after its deployment started: it is placed without
	// the deployment (reconcile_scale.go).
	OutsideDeployment() bool
}

// allocStopResult contains the information required to stop a single allocation
type allocStopResult struct {
	alloc             *structs.Allocation
	clientStatus      string
	statusDescription string
	followupEvalID    string
}

// allocPlaceResult contains the information required to place a single
// allocation
type allocPlaceResult struct {
	name          string
	canary        bool
	taskGroup     *structs.TaskGroup
	previousAlloc *structs.Allocation
	reschedule    bool
	lost          bool

	// unplaced (Norca): the replacement of an allocation that was lost or
	// migrated before, when no node had room for it.
	unplaced bool

	// hold (Norca): what holds the current version back from the place. A canary has none.
	hold versionHold

	// outsideDeployment (Norca): added to the group by a scale up after its
	// deployment started (reconcile_scale.go).
	outsideDeployment bool
}

func (a allocPlaceResult) OutsideDeployment() bool                 { return a.outsideDeployment }
func (a allocPlaceResult) TaskGroup() *structs.TaskGroup           { return a.taskGroup }
func (a allocPlaceResult) Name() string                            { return a.name }
func (a allocPlaceResult) Canary() bool                            { return a.canary }
func (a allocPlaceResult) PreviousAllocation() *structs.Allocation { return a.previousAlloc }
func (a allocPlaceResult) IsRescheduling() bool                    { return a.reschedule }
func (a allocPlaceResult) StopPreviousAlloc() (bool, string)       { return false, "" }
func (a allocPlaceResult) Hold() versionHold                       { return a.hold }
func (a allocPlaceResult) PreviousLost() bool {
	return a.lost || a.unplaced && a.previousAlloc.ClientStatus == structs.AllocClientStatusLost
}

// allocDestructiveResult contains the information required to do a destructive
// update. Destructive changes should be applied atomically, as in the old alloc
// is only stopped if the new one can be placed.
type allocDestructiveResult struct {
	placeName             string
	placeTaskGroup        *structs.TaskGroup
	stopAlloc             *structs.Allocation
	stopStatusDescription string
}

// waitsForEnd returns whether the update only stops the allocation, when there is a node for what
// replaces it (Norca). That is placed after the end that the client reports.
func (a allocDestructiveResult) waitsForEnd() bool { return a.stopAlloc.WaitsForClientEnd() }

func (a allocDestructiveResult) TaskGroup() *structs.TaskGroup           { return a.placeTaskGroup }
func (a allocDestructiveResult) Name() string                            { return a.placeName }
func (a allocDestructiveResult) Canary() bool                            { return false }
func (a allocDestructiveResult) PreviousAllocation() *structs.Allocation { return a.stopAlloc }
func (a allocDestructiveResult) IsRescheduling() bool                    { return false }
func (a allocDestructiveResult) StopPreviousAlloc() (bool, string) {
	return true, a.stopStatusDescription
}
func (a allocDestructiveResult) Hold() versionHold       { return holdNone }
func (a allocDestructiveResult) PreviousLost() bool      { return false }
func (a allocDestructiveResult) OutsideDeployment() bool { return false }

// allocMatrix is a mapping of task groups to their allocation set.
type allocMatrix map[string]allocSet

// newAllocMatrix takes a job and the existing allocations for the job and
// creates an allocMatrix
func newAllocMatrix(job *structs.Job, allocs []*structs.Allocation) allocMatrix {
	m := allocMatrix(make(map[string]allocSet))
	for _, a := range allocs {
		s, ok := m[a.TaskGroup]
		if !ok {
			s = make(map[string]*structs.Allocation)
			m[a.TaskGroup] = s
		}
		s[a.ID] = a
	}

	if job != nil {
		for _, tg := range job.TaskGroups {
			if _, ok := m[tg.Name]; !ok {
				m[tg.Name] = make(map[string]*structs.Allocation)
			}
		}
	}
	return m
}

// groupOrder returns the names of the groups in the matrix: those of the job
// in its order, then by name those the job does not have any more.
func (m allocMatrix) groupOrder(job *structs.Job) []string {
	order := make([]string, 0, len(m))
	if job != nil {
		for _, tg := range job.TaskGroups {
			if _, ok := m[tg.Name]; ok {
				order = append(order, tg.Name)
			}
		}
	}
	removed := len(order)
	for name := range m {
		if job == nil || job.LookupTaskGroup(name) == nil {
			order = append(order, name)
		}
	}
	slices.Sort(order[removed:])
	return order
}

// allocSet is a set of allocations with a series of helper functions defined
// that help reconcile state.
type allocSet map[string]*structs.Allocation

// GoString provides a human readable view of the set
func (a allocSet) GoString() string {
	if len(a) == 0 {
		return "[]"
	}

	start := fmt.Sprintf("len(%d) [\n", len(a))
	var s []string
	for k, v := range a {
		s = append(s, fmt.Sprintf("%q: %v", k, v.Name))
	}
	return start + strings.Join(s, "\n") + "]"
}

// nameSet returns the set of allocation names
func (a allocSet) nameSet() map[string]struct{} {
	names := make(map[string]struct{}, len(a))
	for _, alloc := range a {
		names[alloc.Name] = struct{}{}
	}
	return names
}

// nameOrder returns the allocations of the set by the index in their name.
// Those with the same index come in the order they were created in, then by
// ID: the order depends on nothing but the set. Whatever decides which
// allocations are placed, stopped or updated goes by it, not by the map.
func (a allocSet) nameOrder() []*structs.Allocation {
	if len(a) == 0 {
		return nil
	}

	// The index is read from the name, so it is read only once.
	type indexed struct {
		index uint
		alloc *structs.Allocation
	}
	order := make([]indexed, 0, len(a))
	for _, alloc := range a {
		order = append(order, indexed{alloc.Index(), alloc})
	}
	slices.SortFunc(order, func(x, y indexed) int {
		if x.index != y.index {
			return cmp.Compare(x.index, y.index)
		}
		if x.alloc.CreateIndex != y.alloc.CreateIndex {
			return cmp.Compare(x.alloc.CreateIndex, y.alloc.CreateIndex)
		}
		return strings.Compare(x.alloc.ID, y.alloc.ID)
	})

	allocs := make([]*structs.Allocation, len(order))
	for i := range order {
		allocs[i] = order[i].alloc
	}
	return allocs
}

// stopOrder returns the allocations of the set in the order in which surplus
// ones are stopped: the highest index first, and of the same index the newest.
func (a allocSet) stopOrder() []*structs.Allocation {
	allocs := a.nameOrder()
	slices.Reverse(allocs)
	return allocs
}

// surplusOrder returns the allocations of the set in the order in which a scale
// down to count stops them: those with an index above the count, then those that
// are not the oldest one of their index, then the rest (Norca).
func (a allocSet) surplusOrder(count int) []*structs.Allocation {
	var above, double, rest []*structs.Allocation
	seen := make(map[uint]bool, len(a))
	for _, alloc := range a.nameOrder() {
		switch index := alloc.Index(); {
		case int(index) >= count:
			above = append(above, alloc)
		case seen[index]:
			double = append(double, alloc)
		default:
			seen[index] = true
			rest = append(rest, alloc)
		}
	}
	order := slices.Concat(rest, double, above)
	slices.Reverse(order)
	return order
}

// filterByUnplaced returns the allocations of the set that were stopped because
// they were lost, had failed or had to migrate, that were preempted, or that are in
// stopping, and that no other one replaced, since no node had room (Norca). It is by
// name, as only the newest one of a name can miss its replacement: that of the newest
// version, since a promoted canary may be older than the one of the version before that
// it replaces. Canaries are left out: they are placed anew as canaries. So is a replacement that
// was stopped because the allocation that it replaced came back.
func (a allocSet) filterByUnplaced(job *structs.Job, stopping allocSet) map[string]*structs.Allocation {
	unplaced := make(map[string]*structs.Allocation)
	for _, alloc := range a.nameOrder() {
		if alloc.Job.CreateIndex != job.CreateIndex || alloc.DeploymentStatus.IsCanary() ||
			alloc.ServerTerminalStatus() && alloc.DesiredDescription == allocReconnected {
			continue
		}
		newest := unplaced[alloc.Name]
		if newest == nil || cmp.Or(cmp.Compare(newest.Job.Version, alloc.Job.Version),
			cmp.Compare(newest.CreateIndex, alloc.CreateIndex)) <= 0 {
			unplaced[alloc.Name] = alloc
		}
	}
	maps.DeleteFunc(unplaced, func(_ string, alloc *structs.Allocation) bool {
		if alloc.IsReplaced(a[alloc.NextAllocation]) {
			return true
		}
		if _, ok := stopping[alloc.ID]; ok {
			return false
		}
		if alloc.DesiredStatus == structs.AllocDesiredStatusEvict {
			return false
		}
		return !alloc.ServerTerminalStatus() ||
			!slices.Contains([]string{allocLost, allocMigrating, allocRescheduled}, alloc.DesiredDescription) && !updatedAfterEnd(alloc)
	})
	return unplaced
}

// updatedAfterEnd returns whether the allocation was stopped for an update, and what replaces it
// is placed after the end that its client reported (Norca).
func updatedAfterEnd(alloc *structs.Allocation) bool {
	return alloc.DesiredDescription == allocUpdating && alloc.ShouldClientStop()
}

// endedForReplacement returns whether the allocation was stopped to be replaced, and its client
// had to report its end before that (Norca).
func endedForReplacement(alloc *structs.Allocation) bool {
	return alloc.ClientTerminalStatus() && alloc.ClientStatus != structs.AllocClientStatusLost && alloc.ShouldClientStop() &&
		(alloc.DesiredStatus == structs.AllocDesiredStatusEvict || alloc.DesiredDescription == allocMigrating || updatedAfterEnd(alloc))
}

// filterByLostUnplaced returns those of filterByUnplaced that were lost, or whose replacement
// waited for the end that their clients reported (filterByToldToStop), so that a replacement
// placed later knows them as one placed at once does (Norca). One with a migrate hint is left
// out: the hint is for the first try, and could hold the place for good. So is one whose job was
// stopped since: what is placed when it starts again takes the place of nothing.
func (a allocSet) filterByLostUnplaced(job *structs.Job) map[string]*structs.Allocation {
	unplaced := a.filterByUnplaced(job, nil)
	maps.DeleteFunc(unplaced, func(_ string, alloc *structs.Allocation) bool {
		if endedForReplacement(alloc) {
			return alloc.PlaceGone
		}
		_, hint := migrateHintFilter(alloc)
		return alloc.DesiredDescription != allocLost || alloc.ClientStatus != structs.AllocClientStatusLost || hint != "" || alloc.PlaceGone
	})
	return unplaced
}

// filterByEndedUnplaced returns those of filterByLostUnplaced that were not lost (Norca).
func (a allocSet) filterByEndedUnplaced(job *structs.Job) map[string]*structs.Allocation {
	unplaced := a.filterByLostUnplaced(job)
	maps.DeleteFunc(unplaced, func(_ string, alloc *structs.Allocation) bool { return !endedForReplacement(alloc) })
	return unplaced
}

// filterByFailedBefore returns the allocations of the set that failed and that belong
// to a job with the same ID that was purged before job was registered (Norca).
func (a allocSet) filterByFailedBefore(job *structs.Job) allocSet {
	before := make(allocSet)
	for id, alloc := range a {
		if alloc.Job.CreateIndex < job.CreateIndex && !alloc.ServerTerminalStatus() &&
			alloc.ClientStatus == structs.AllocClientStatusFailed {
			before[id] = alloc
		}
	}
	return before
}

// filterByFailedUnreplaced returns the allocations of the set that failed and have no
// replacement yet, without those that are stopped (Norca).
func (a allocSet) filterByFailedUnreplaced() allocSet {
	failed := make(allocSet)
	for id, alloc := range a {
		if alloc.ClientStatus == structs.AllocClientStatusFailed && !alloc.ServerTerminalStatus() && alloc.NextAllocation == "" {
			failed[id] = alloc
		}
	}
	return failed
}

// filterByMoving returns the allocations of the set that are to migrate, that did not
// fail, and that no other one of all replaces (Norca).
func (a allocSet) filterByMoving(all allocSet) allocSet {
	moving := make(allocSet)
	for id, alloc := range a {
		if alloc.DesiredTransition.ShouldMigrate() && !alloc.ServerTerminalStatus() &&
			alloc.ClientStatus != structs.AllocClientStatusFailed &&
			!slices.ContainsFunc(replacementChain(alloc, all), func(next *structs.Allocation) bool { return !next.ServerTerminalStatus() }) {
			moving[id] = alloc
		}
	}
	return moving
}

// filterByIndexBelow returns the allocations of the set that have an index below
// limit (Norca).
func (a allocSet) filterByIndexBelow(limit int) allocSet {
	below := make(allocSet)
	for id, alloc := range a {
		if int(alloc.Index()) < limit {
			below[id] = alloc
		}
	}
	return below
}

// filterByOlder returns the allocations of the set that have an older version than job (Norca).
func (a allocSet) filterByOlder(job *structs.Job) allocSet {
	older := make(allocSet)
	for id, alloc := range a {
		if alloc.Job.CreateIndex < job.CreateIndex || alloc.Job.Version < job.Version {
			older[id] = alloc
		}
	}
	return older
}

// placesBelow returns how many names with an index below limit the set has that no
// allocation of present has (Norca).
func (a allocSet) placesBelow(limit int, present allocSet) int {
	if len(a) == 0 {
		return 0
	}
	names := present.nameSet()
	before := len(names)
	for _, alloc := range a.filterByIndexBelow(limit) {
		names[alloc.Name] = struct{}{}
	}
	return len(names) - before
}

// difference returns a new allocSet that has all the existing item except those
// contained within the other allocation sets
func (a allocSet) difference(others ...allocSet) allocSet {
	diff := make(map[string]*structs.Allocation)
OUTER:
	for k, v := range a {
		for _, other := range others {
			if _, ok := other[k]; ok {
				continue OUTER
			}
		}
		diff[k] = v
	}
	return diff
}

// union returns a new allocSet that has the union of the two allocSets.
// Conflicts prefer the last passed allocSet containing the value
func (a allocSet) union(others ...allocSet) allocSet {
	union := make(map[string]*structs.Allocation, len(a))
	order := []allocSet{a}
	order = append(order, others...)

	for _, set := range order {
		for k, v := range set {
			union[k] = v
		}
	}

	return union
}

// fromKeys returns an alloc set matching the passed keys
func (a allocSet) fromKeys(keys ...[]string) allocSet {
	from := make(map[string]*structs.Allocation)
	for _, set := range keys {
		for _, k := range set {
			if alloc, ok := a[k]; ok {
				from[k] = alloc
			}
		}
	}
	return from
}

// filterByTainted takes a set of tainted nodes and filters the allocation set
// into the following groups:
// 1. Those that exist on untainted nodes
// 2. Those exist on nodes that are draining
// 3. Those that exist on lost nodes or have expired
// 4. Those that are on nodes that are disconnected, but have not had their ClientState set to unknown
// 5. Those that are on a node that has reconnected.
// 6. Those that are in a state that results in a noop.
func (a allocSet) filterByTainted(taintedNodes map[string]*structs.Node, serverSupportsDisconnectedClients bool, now time.Time) (untainted, migrate, lost, disconnecting, reconnecting, ignore allocSet) {
	untainted = make(map[string]*structs.Allocation)
	migrate = make(map[string]*structs.Allocation)
	lost = make(map[string]*structs.Allocation)
	disconnecting = make(map[string]*structs.Allocation)
	reconnecting = make(map[string]*structs.Allocation)
	ignore = make(map[string]*structs.Allocation)

	for _, alloc := range a {
		// make sure we don't apply any reconnect logic to task groups
		// without max_client_disconnect
		supportsDisconnectedClients := alloc.SupportsDisconnectedClients(serverSupportsDisconnectedClients)

		reconnect := false
		expired := false

		// Only compute reconnect for unknown, running, and failed since they
		// need to go through the reconnect logic.
		if supportsDisconnectedClients &&
			(alloc.ClientStatus == structs.AllocClientStatusUnknown ||
				alloc.ClientStatus == structs.AllocClientStatusRunning ||
				alloc.ClientStatus == structs.AllocClientStatusFailed) {
			reconnect = alloc.NeedsToReconnect()
			if reconnect {
				expired = alloc.Expired(now)
			}
		}

		// (Norca) One that the servers have stopped while its client was
		// disconnected is not stopped again: the client learns it when it is
		// back. Until it reports, there is nothing left to do.
		if reconnect && alloc.ServerTerminalStatus() {
			ignore[alloc.ID] = alloc
			continue
		}

		// Failed allocs that need to be reconnected must be added to
		// reconnecting so that they can be handled as a failed reconnect.
		if supportsDisconnectedClients &&
			reconnect &&
			alloc.DesiredStatus == structs.AllocDesiredStatusRun &&
			alloc.ClientStatus == structs.AllocClientStatusFailed {
			reconnecting[alloc.ID] = alloc
			continue
		}

		taintedNode, nodeIsTainted := taintedNodes[alloc.NodeID]
		if taintedNode != nil {
			// Group disconnecting
			switch taintedNode.Status {
			case structs.NodeStatusDisconnected:
				if supportsDisconnectedClients {

					// Filter running allocs on a node that is disconnected to be marked as unknown.
					// (Norca) With a max_client_disconnect of 0 there is
					// no time to wait for the client: it is lost at once.
					if alloc.ClientStatus == structs.AllocClientStatusRunning {
						if alloc.DisconnectTimeout(now).After(now) {
							disconnecting[alloc.ID] = alloc
						} else {
							lost[alloc.ID] = alloc
						}
						continue
					}
					// Filter pending allocs on a node that is disconnected to be marked as lost.
					// (Norca) Not those that are stopped: they have
					// no place in the group that one would take.
					if alloc.ClientStatus == structs.AllocClientStatusPending && !alloc.ServerTerminalStatus() {
						lost[alloc.ID] = alloc
						continue
					}
				} else if !alloc.TerminalStatus() {
					lost[alloc.ID] = alloc
					continue
				}
			case structs.NodeStatusReady:
				// Filter reconnecting allocs on a node that is now connected.
				if reconnect {
					if expired {
						lost[alloc.ID] = alloc
						continue
					}

					reconnecting[alloc.ID] = alloc
					continue
				}
			default:
			}
		}

		if alloc.TerminalStatus() && !reconnect {
			// Allocs the servers stopped, if supportsDisconnectedClient and
			// not reconnect, are probably stopped replacements and should be
			// ignored. (Norca) One that ended by itself is not: it failed and
			// is rescheduled.
			if supportsDisconnectedClients && alloc.ServerTerminalStatus() {
				ignore[alloc.ID] = alloc
				continue
			}

			// Terminal allocs, if not reconnect, are always untainted as they
			// should never be migrated.
			untainted[alloc.ID] = alloc
			continue
		}

		// Expired unknown allocs are lost, (Norca) also those that were to migrate
		if supportsDisconnectedClients && alloc.Expired(now) {
			lost[alloc.ID] = alloc
			continue
		}

		// Non-terminal allocs that should migrate should always migrate
		if alloc.DesiredTransition.ShouldMigrate() {
			migrate[alloc.ID] = alloc
			continue
		}

		// Acknowledge unknown allocs that we want to reconnect eventually.
		if supportsDisconnectedClients &&
			alloc.ClientStatus == structs.AllocClientStatusUnknown &&
			alloc.DesiredStatus == structs.AllocDesiredStatusRun {
			untainted[alloc.ID] = alloc
			continue
		}

		// Ignore failed allocs that need to be reconnected and that have been
		// marked to stop by the server.
		if supportsDisconnectedClients &&
			reconnect &&
			alloc.ClientStatus == structs.AllocClientStatusFailed &&
			alloc.DesiredStatus == structs.AllocDesiredStatusStop {
			ignore[alloc.ID] = alloc
			continue
		}

		if !nodeIsTainted {
			// Filter allocs on a node that is now re-connected to be resumed.
			if reconnect {
				if expired {
					lost[alloc.ID] = alloc
					continue
				}
				reconnecting[alloc.ID] = alloc
				continue
			}

			// Otherwise, Node is untainted so alloc is untainted
			untainted[alloc.ID] = alloc
			continue
		}

		// Allocs on GC'd (nil) or lost nodes are Lost
		if taintedNode == nil || taintedNode.TerminalStatus() {
			lost[alloc.ID] = alloc
			continue
		}

		// All other allocs are untainted
		untainted[alloc.ID] = alloc
	}

	return
}

// filterByRescheduleable filters the allocation set to return the set of allocations that are either
// untainted or a set of allocations that must be rescheduled now. Allocations that can be rescheduled
// at a future time are also returned so that we can create follow up evaluations for them. Allocs are
// skipped or considered untainted according to logic defined in shouldFilter method.
// all holds the allocations of the group, and job is the job as it is now (Norca).
func (a allocSet) filterByRescheduleable(all allocSet, job *structs.Job, isBatch, isDisconnecting bool, now time.Time, evalID string, deployment *structs.Deployment) (allocSet, allocSet, []*delayedRescheduleInfo) {
	untainted := make(map[string]*structs.Allocation)
	rescheduleNow := make(map[string]*structs.Allocation)
	rescheduleLater := []*delayedRescheduleInfo{}

	for _, alloc := range a {
		// Ignore disconnecting allocs that are already unknown. This can happen
		// in the case of canaries that are interrupted by a disconnect.
		if isDisconnecting && alloc.ClientStatus == structs.AllocClientStatusUnknown {
			continue
		}

		var eligibleNow, eligibleLater bool
		var rescheduleTime time.Time

		// Ignore failing allocs that have already been rescheduled.
		// Only failed or disconnecting allocs should be rescheduled.
		// Protects against a bug allowing rescheduling running allocs.
		if alloc.TerminalStatus() && alloc.IsReplaced(all[alloc.NextAllocation]) {
			continue
		}

		isUntainted, ignore := shouldFilter(alloc, job, isBatch)
		if isUntainted && !isDisconnecting {
			untainted[alloc.ID] = alloc
		}

		if ignore {
			continue
		}

		eligibleNow, eligibleLater, rescheduleTime = updateByReschedulable(alloc, now, evalID, deployment, isDisconnecting)
		if eligibleNow {
			rescheduleNow[alloc.ID] = alloc
			// (Norca) An unknown one of a batch job is untainted above
			delete(untainted, alloc.ID)
			continue
		}

		// If the failed alloc is not eligible for rescheduling now we
		// add it to the untainted set.
		untainted[alloc.ID] = alloc

		if eligibleLater {
			rescheduleLater = append(rescheduleLater, &delayedRescheduleInfo{alloc.ID, alloc, rescheduleTime})
		}

	}
	return untainted, rescheduleNow, rescheduleLater
}

// shouldFilter returns whether the alloc should be ignored or considered untainted.
//
// Ignored allocs are filtered out.
// Untainted allocs count against the desired total.
//
// If desired state is stop or evict - ignore. The work of a batch job that is done is
// settled before (settleBatch).
//
// Filtering logic for batch jobs:
// If client status is not failed - untainted
//
// Filtering logic for service jobs:
// If client status is complete/lost - ignore
func shouldFilter(alloc *structs.Allocation, job *structs.Job, isBatch bool) (untainted, ignore bool) {
	if alloc.ServerTerminalStatus() {
		return false, true
	}
	if isBatch {
		// (Norca) Where interrupted work is not done again, what was stopped has not failed, also
		// when a task failed because of it
		return alloc.ClientStatus != structs.AllocClientStatusFailed || alloc.StoppedByClient(job), false
	}
	return false, alloc.ClientStatus == structs.AllocClientStatusComplete || alloc.ClientStatus == structs.AllocClientStatusLost
}

// failedAfterHealthy returns whether the allocation failed after its deployment had
// counted it as healthy (Norca).
func failedAfterHealthy(alloc *structs.Allocation) bool {
	return alloc.ClientStatus == structs.AllocClientStatusFailed && alloc.DeploymentStatus.IsHealthy()
}

// updateByReschedulable is a helper method that encapsulates logic for whether a failed allocation
// should be rescheduled now, later or left in the untainted set
func updateByReschedulable(alloc *structs.Allocation, now time.Time, evalID string, d *structs.Deployment, isDisconnecting bool) (rescheduleNow, rescheduleLater bool, rescheduleTime time.Time) {
	unknown := !isDisconnecting && alloc.ClientStatus == structs.AllocClientStatusUnknown

	// (Norca) An unknown one that is not rescheduled is replaced when its timeout
	// is over, whatever the deployment does. No evaluation waits for that when it
	// has none, or when it has this one, which came before the timeout.
	if unknown && (alloc.FollowupEvalID == evalID || alloc.FollowupEvalID == "") && !alloc.DesiredTransition.ShouldForceReschedule() {
		lastDisconnectTime := alloc.LastUnknown()
		if _, eligible := alloc.NextRescheduleTimeByTime(lastDisconnectTime); !eligible {
			timeout := alloc.DisconnectTimeout(lastDisconnectTime)
			return false, timeout.After(now), timeout
		}
	}

	// If the allocation is part of an ongoing active deployment, we only allow it to reschedule
	// if it has been marked eligible
	// (Norca) One that was healthy before it failed needs no mark: its health is not
	// changed any more, so the deployment watcher does not see it as unhealthy.
	if d != nil && alloc.DeploymentID == d.ID && d.Active() && !alloc.DesiredTransition.ShouldReschedule() &&
		!failedAfterHealthy(alloc) {
		return
	}

	// Check if the allocation is marked as it should be force rescheduled
	if alloc.DesiredTransition.ShouldForceReschedule() {
		rescheduleNow = true
	}

	// Reschedule if the eval ID matches the alloc's followup evalID or if its close to its reschedule time
	var eligible bool
	switch {
	case isDisconnecting:
		rescheduleTime, eligible = alloc.NextRescheduleTimeByTime(now)

	case unknown:
		// (Norca) The evaluation that was to do it may have come when the group had
		// no place for it.
		rescheduleTime, eligible = alloc.NextRescheduleTimeByTime(alloc.LastUnknown())

	default:
		rescheduleTime, eligible = alloc.NextRescheduleTime()
	}

	if eligible && (alloc.FollowupEvalID == evalID || rescheduleTime.Sub(now) <= RescheduleWindowSize) {
		rescheduleNow = true
		return
	}

	if eligible && (alloc.FollowupEvalID == "" || isDisconnecting) {
		rescheduleLater = true
	}

	return
}

// filterByTerminal filters out terminal allocs
func filterByTerminal(untainted allocSet) (nonTerminal allocSet) {
	nonTerminal = make(map[string]*structs.Allocation)
	for id, alloc := range untainted {
		if !alloc.TerminalStatus() {
			nonTerminal[id] = alloc
		}
	}
	return
}

// filterByNotComplete filters out the allocations that ended without a failure (Norca).
func (a allocSet) filterByNotComplete() allocSet {
	remaining := make(allocSet)
	for id, alloc := range a {
		if alloc.ClientStatus != structs.AllocClientStatusComplete {
			remaining[id] = alloc
		}
	}
	return remaining
}

// filterByServerTerminal filters out the allocations that are stopped already.
// Those that ended by themselves stay: only one that is stopped is garbage
// collected while its job lives, whatever the reschedule policy says.
func filterByServerTerminal(allocs allocSet) allocSet {
	remaining := make(allocSet)
	for id, alloc := range allocs {
		if !alloc.ServerTerminalStatus() {
			remaining[id] = alloc
		}
	}
	return remaining
}

// filterByDeployment filters allocations into two sets, those that match the
// given deployment ID and those that don't
func (a allocSet) filterByDeployment(id string) (match, nonmatch allocSet) {
	match = make(map[string]*structs.Allocation)
	nonmatch = make(map[string]*structs.Allocation)
	for _, alloc := range a {
		if alloc.DeploymentID == id {
			match[alloc.ID] = alloc
		} else {
			nonmatch[alloc.ID] = alloc
		}
	}
	return
}

// delayByStopAfterClientDisconnect returns a delay for any lost allocation that's got a
// stop_after_client_disconnect configured
func (a allocSet) delayByStopAfterClientDisconnect(now time.Time) (later []*delayedRescheduleInfo) {
	for _, a := range a.nameOrder() {
		if !a.ShouldClientStop() {
			continue
		}

		t := a.WaitClientStop()

		if t.After(now) {
			later = append(later, &delayedRescheduleInfo{
				allocID:        a.ID,
				alloc:          a,
				rescheduleTime: t,
			})
		}
	}
	return later
}

// filterByClientStop returns the stopped allocations of the set that were lost, or
// are with this plan, and that their clients may still run, because the time of
// stop_after_client_disconnect is not over (Norca). One with a replacement is not
// among them. The evaluation that waited for an allocation, and those that come
// after it, find the time over also when a second of it is left, like that of a
// rescheduling: the allocation is stored as lost a little after that evaluation
// was made.
func (a allocSet) filterByClientStop(tainted map[string]*structs.Node, now time.Time, evalID string) allocSet {
	stopping := make(allocSet)
	for id, alloc := range a {
		stored := alloc.ClientStatus == structs.AllocClientStatusLost && alloc.ServerTerminalStatus() && alloc.WasLost()
		if !stored && !stoppedGetsLost(alloc, tainted, now) || alloc.NextAllocation != "" || !alloc.ShouldClientStop() {
			continue
		}
		left := alloc.WaitClientStop().Sub(now)
		if left > RescheduleWindowSize || left > 0 && alloc.FollowupEvalID != evalID && alloc.FollowupEvalID != "" {
			stopping[id] = alloc
		}
	}
	return stopping
}

// filterByToldToStop returns the allocations of the set that were stopped before, and whose places
// wait for the end that their clients report (Norca). No evaluation has to come at a time for them:
// one comes with that end, or when the node is lost. A name that another one runs with is not
// among them, like that of the allocation that a promoted canary replaced.
func (a allocSet) filterByToldToStop(tainted map[string]*structs.Node, now time.Time) allocSet {
	told := make(allocSet)
	for id, alloc := range a {
		if alloc.ServerTerminalStatus() && alloc.WaitsForClientEnd() && !stoppedGetsLost(alloc, tainted, now) {
			told[id] = alloc
		}
	}
	if len(told) == 0 {
		return told
	}
	// A canary stands beside the others until its promotion
	type place struct {
		name   string
		canary bool
	}
	taken := make(map[place]struct{})
	for _, alloc := range a {
		if !alloc.TerminalStatus() {
			taken[place{alloc.Name, alloc.DeploymentStatus.IsCanary()}] = struct{}{}
		}
	}
	maps.DeleteFunc(told, func(_ string, alloc *structs.Allocation) bool {
		_, ok := taken[place{alloc.Name, alloc.DeploymentStatus.IsCanary()}]
		return ok
	})
	return told
}

// filterByNoFollowup returns the allocations of the set that no evaluation comes
// for after the one with the given ID (Norca).
func (a allocSet) filterByNoFollowup(evalID string) allocSet {
	without := make(allocSet)
	for id, alloc := range a {
		if alloc.FollowupEvalID == "" || alloc.FollowupEvalID == evalID {
			without[id] = alloc
		}
	}
	return without
}

// delayByMaxClientDisconnect returns a delay for any unknown allocation
// that's got a max_client_reconnect configured
func (a allocSet) delayByMaxClientDisconnect(now time.Time) ([]*delayedRescheduleInfo, error) {
	var later []*delayedRescheduleInfo

	for _, alloc := range a {
		timeout := alloc.DisconnectTimeout(now)
		if !timeout.After(now) {
			return nil, errors.New("unable to computing disconnecting timeouts")
		}

		later = append(later, &delayedRescheduleInfo{
			allocID:        alloc.ID,
			alloc:          alloc,
			rescheduleTime: timeout,
		})
	}

	return later, nil
}

// filterByReplacedUnknown returns the unknown allocations of the set that have a
// replacement in their present disconnection; all holds the allocations of the
// group (Norca).
func (a allocSet) filterByReplacedUnknown(all allocSet) allocSet {
	replaced := make(allocSet)
	for id, alloc := range a {
		if alloc.ClientStatus == structs.AllocClientStatusUnknown && alloc.IsReplaced(all[alloc.NextAllocation]) {
			replaced[id] = alloc
		}
	}
	return replaced
}

// filterByFailedReplaced returns the allocations of the set that failed and have a
// replacement, but are not stopped; all holds the allocations of the group (Norca).
func (a allocSet) filterByFailedReplaced(all allocSet) allocSet {
	replaced := make(allocSet)
	for id, alloc := range a {
		if alloc.ClientStatus == structs.AllocClientStatusFailed && !alloc.ServerTerminalStatus() &&
			alloc.IsReplaced(all[alloc.NextAllocation]) {
			replaced[id] = alloc
		}
	}
	return replaced
}

// filterOutByClientStatus returns all allocs from the set without the specified client status.
func (a allocSet) filterOutByClientStatus(clientStatus string) allocSet {
	allocs := make(allocSet)
	for _, alloc := range a {
		if alloc.ClientStatus != clientStatus {
			allocs[alloc.ID] = alloc
		}
	}

	return allocs
}

// filterByClientStatus returns allocs from the set with the specified client status.
func (a allocSet) filterByClientStatus(clientStatus string) allocSet {
	allocs := make(allocSet)
	for _, alloc := range a {
		if alloc.ClientStatus == clientStatus {
			allocs[alloc.ID] = alloc
		}
	}

	return allocs
}

// allocNameIndex is used to select allocation names for placement or removal
// given an existing set of placed allocations.
type allocNameIndex struct {
	job, taskGroup string
	count          int
	b              structs.Bitmap

	// duplicates is used to store duplicate allocation indexes which are
	// currently present within the index tracking. The map key is the index,
	// and the current count of duplicates. The map is only accessed within a
	// single routine and multiple times per job scheduler invocation,
	// therefore no lock is used.
	duplicates map[uint]int
}

// newAllocNameIndex returns an allocNameIndex for use in selecting names of
// allocations to create or stop. It takes the job and task group name, desired
// count and any existing allocations as input.
func newAllocNameIndex(job, taskGroup string, count int, in allocSet) *allocNameIndex {

	bitMap, duplicates := bitmapFrom(in, uint(count))

	return &allocNameIndex{
		count:      count,
		b:          bitMap,
		job:        job,
		taskGroup:  taskGroup,
		duplicates: duplicates,
	}
}

// bitmapFrom creates a bitmap from the given allocation set and a minimum size
// maybe given. The size of the bitmap is as the larger of the passed minimum
// and the maximum alloc index of the passed input (byte aligned).
func bitmapFrom(input allocSet, minSize uint) (structs.Bitmap, map[uint]int) {
	var max uint
	for _, a := range input {
		if num := a.Index(); num > max {
			max = num
		}
	}

	if l := uint(len(input)); minSize < l {
		minSize = l
	}

	if max < minSize {
		max = minSize
	} else if max%8 == 0 {
		// This may be possible if the job was scaled down. We want to make sure
		// that the max index is not byte-aligned otherwise we will overflow
		// the bitmap.
		max++
	}

	if max == 0 {
		max = 8
	}

	// byteAlign the count
	if remainder := max % 8; remainder != 0 {
		max = max + 8 - remainder
	}

	bitmap, err := structs.NewBitmap(max)
	if err != nil {
		panic(err)
	}

	// Initialize our duplicates mapping, allowing us to store a non-nil map
	// at the cost of 48 bytes.
	duplicates := make(map[uint]int)

	// Iterate through the allocSet input and hydrate the bitmap. We check that
	// the bitmap does not contain the index first, so we can track duplicate
	// entries.
	for _, a := range input {

		allocIndex := a.Index()

		if bitmap.Check(allocIndex) {
			duplicates[allocIndex]++
		} else {
			bitmap.Set(allocIndex)
		}
	}

	return bitmap, duplicates
}

// Highest removes and returns the highest n used names. The returned set
// can be less than n if there aren't n names set in the index
func (a *allocNameIndex) Highest(n uint) map[string]struct{} {
	h := make(map[string]struct{}, n)
	for i := a.b.Size(); i > uint(0) && uint(len(h)) < n; i-- {
		// Use this to avoid wrapping around b/c of the unsigned int
		idx := i - 1
		if a.b.Check(idx) {
			a.b.Unset(idx)
			h[structs.AllocName(a.job, a.taskGroup, idx)] = struct{}{}
		}
	}

	return h
}

// IsDuplicate checks whether the passed allocation index is duplicated within
// the tracking.
func (a *allocNameIndex) IsDuplicate(idx uint) bool {
	val, ok := a.duplicates[idx]
	return ok && val > 0
}

// UnsetIndex unsets the index as having its name used
func (a *allocNameIndex) UnsetIndex(idx uint) {

	// If this index is a duplicate, remove the duplicate entry. Otherwise, we
	// can remove it from the bitmap tracking.
	if num, ok := a.duplicates[idx]; ok {
		if num--; num > 0 {
			a.duplicates[idx] = num
		} else {
			delete(a.duplicates, idx)
		}
	} else {
		a.b.Unset(idx)
	}
}

// hold sets the indexes of the allocations as used: their places are held (Norca).
func (a *allocNameIndex) hold(held allocSet) {
	for _, alloc := range held {
		if idx := alloc.Index(); idx < a.b.Size() {
			a.b.Set(idx)
		}
	}
}

// NextCanaries returns the next n names for use as canaries. The existing canaries
// and destructive updates are also passed in. (Norca) The names stay free in the
// index: the canaries stand beside the allocations with these names, which may still
// have to be replaced.
func (a *allocNameIndex) NextCanaries(n uint, existing, destructive allocSet) []string {
	next := make([]string, 0, n)

	// Create a name index
	existingNames := existing.nameSet()
	used := slices.Clone(a.b)

	// First select indexes from the allocations that are undergoing
	// destructive updates. This way we avoid duplicate names as they will get
	// replaced. As this process already takes into account duplicate checking,
	// we can discard the duplicate mapping when generating the bitmap.
	dmap, _ := bitmapFrom(destructive, uint(a.count))
	remainder := n
	for _, idx := range dmap.IndexesInRange(true, uint(0), uint(a.count)-1) {
		name := structs.AllocName(a.job, a.taskGroup, uint(idx))
		if _, exists := existingNames[name]; !exists {
			next = append(next, name)
			used.Set(uint(idx))

			// If we have enough, return
			remainder = n - uint(len(next))
			if remainder == 0 {
				return next
			}
		}
	}

	// Get the set of unset names that can be used
	for _, idx := range used.IndexesInRange(false, uint(0), uint(a.count)-1) {
		name := structs.AllocName(a.job, a.taskGroup, uint(idx))
		if _, exists := existingNames[name]; !exists {
			next = append(next, name)
			used.Set(uint(idx))

			// If we have enough, return
			remainder = n - uint(len(next))
			if remainder == 0 {
				return next
			}
		}
	}

	// We have exhausted the preferred and free set. Pick starting from n to
	// n+remainder, to avoid overlapping where possible. An example is the
	// desired count is 3 and we want 5 canaries. The first 3 canaries can use
	// index [0, 1, 2] but after that we prefer picking indexes [3, 4] so that
	// we do not overlap. Once the canaries are promoted, these would be the
	// allocations that would be shut down as well. (Norca) The name of a canary that
	// runs is not free.
	for i := uint(a.count); uint(len(next)) < n; i++ {
		name := structs.AllocName(a.job, a.taskGroup, i)
		if _, exists := existingNames[name]; !exists {
			next = append(next, name)
		}
	}

	return next
}

// hasFree returns whether an index below the count has no name (Norca).
func (a *allocNameIndex) hasFree() bool {
	return len(a.free()) > 0
}

// free returns the indexes below the count that no allocation has, in their order (Norca).
func (a *allocNameIndex) free() []int {
	if a.count == 0 {
		return nil
	}
	return a.b.IndexesInRange(false, 0, uint(a.count)-1)
}

// Next returns the next n names for use as new placements and sets them as
// used.
func (a *allocNameIndex) Next(n uint) []string {
	next := make([]string, 0, n)

	// Get the set of unset names that can be used
	remainder := n
	for _, idx := range a.b.IndexesInRange(false, uint(0), uint(a.count)-1) {
		next = append(next, structs.AllocName(a.job, a.taskGroup, uint(idx)))
		a.b.Set(uint(idx))

		// If we have enough, return
		remainder = n - uint(len(next))
		if remainder == 0 {
			return next
		}
	}

	// We have exhausted the free set, now just pick overlapping indexes
	var i uint
	for i = 0; i < remainder; i++ {
		next = append(next, structs.AllocName(a.job, a.taskGroup, i))
		a.b.Set(i)
	}

	return next
}
