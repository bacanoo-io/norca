// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"maps"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The approval gate (Norca). A gated job version (Job.Gated) that changes
// allocations gets a deployment in pending, with a gate, and the deployment
// holds the version until an operator approves it (Deployment.Run) or
// rejects it (Deployment.Fail). While it holds, nothing of the version is
// placed, stopped or updated; an allocation that is lost or failed is
// replaced, as a paused deployment replaces it, and one on a draining node
// is migrated, but with the job version of the allocation it replaces and
// outside the deployment, so that the previous version keeps running; one
// whose client was disconnected reconnects with the version it runs. A
// gated version that changes no allocation (count 0 and nothing running)
// has nothing to hold; it keeps its mark, so that a scale up of it waits.

// computeGateHold sets gateHold. With the deployment of the job's version
// known, the version is held while that deployment waits for approval.
// Without one, a gated version is held when it changes allocations: a dry
// run of the reconciler, without the hold, tells, and the deployment is then
// created pending, before the groups are reconciled, so that the first
// evaluation of the version places nothing of it either. A change that only
// stops allocations (a count lowered to 0) is held too, although its
// deployment has nothing to place (re-review finding N1).
func (a *allocReconciler) computeGateHold() {
	if a.deployment != nil {
		a.gateHold = a.deployment.WaitsForApproval()
		return
	}
	if !a.job.Gated || a.gateDryRun {
		return
	}

	dry := *a
	dry.gateDryRun = true
	dry.allocUpdateFn = gateDryRunUpdateFn
	dry.result = newReconcileResults()
	dry.computeDeploymentPaused()
	dry.computeDeploymentComplete(newAllocMatrix(a.job, a.existingAllocs))
	if dry.result.deployment == nil && !dry.result.changesAllocations(a.job) {
		return
	}

	a.gateHold = true
	d := structs.NewDeployment(a.job, a.evalPriority)
	d.Status = structs.DeploymentStatusPending
	d.StatusDescription = structs.DeploymentStatusDescriptionWaitingForApproval
	d.Gate = &structs.DeploymentGate{WaitingSince: a.now.UnixNano()}
	a.deployment = d
	a.result.deployment = d
}

// gateDryRunUpdateFn tells, for the dry run of computeGateHold, which
// allocations the version changes, without the placement check of an
// in-place update: an in-place and a destructive update both make the
// version one that creates a deployment.
func gateDryRunUpdateFn(existing *structs.Allocation, newJob *structs.Job,
	newTG *structs.TaskGroup) (ignore, destructive bool, updated *structs.Allocation) {

	if existing.Job.JobModifyIndex == newJob.JobModifyIndex {
		return true, false, nil
	}
	if c := structs.TasksUpdated(newJob, existing.Job, newTG.Name); c.Modified {
		return false, true, nil
	}
	if existing.TerminalStatus() {
		return true, false, nil
	}
	return false, true, nil
}

// changesAllocations reports whether the results, computed without the hold
// of the gate, place, update or stop allocations for the version job itself.
// The replacement of a lost, failed or migrating allocation of another
// version is a change: only the hold makes it keep the version it replaces,
// without it the replacement runs job. The stops of the replaced allocations
// are not changes of the version.
func (r *reconcileResults) changesAllocations(job *structs.Job) bool {
	if len(r.destructiveUpdate) > 0 || len(r.inplaceUpdate) > 0 {
		return true
	}
	for _, p := range r.place {
		if p.previousAlloc == nil || p.previousAlloc.Job.JobModifyIndex != job.JobModifyIndex {
			return true
		}
	}
	for _, s := range r.stop {
		if s.statusDescription == allocNotNeeded {
			return true
		}
	}
	return false
}

// superseded returns the allocations of reconnecting that the group goes on without.
// One of an older version is stopped, and one of the job takes its place.
// While places wait (at the gate, before the promotion of the canaries, and with a
// paused or failed deployment) the version before keeps running, and its allocations
// reconnect: all but one whose place a newer version has, and at the gate those that the
// version that runs has no place for. Work that must not start twice goes on as well, unless
// the job has other work now.
func (a *allocReconciler) superseded(group *structs.TaskGroup, dstate *structs.DeploymentState, reconnecting, all allocSet) allocSet {
	superseded := make(allocSet)
	if !a.gateHold {
		canaries := hasUnpromotedCanaries(dstate) || a.deployment == nil && !group.Update.IsEmpty() && group.Update.Canary > 0
		waits := a.deploymentPaused || a.deploymentFailed || canaries
		holds := group.ReschedulePolicy.HoldsInterrupted()
		for id, alloc := range reconnecting {
			goesOn := waits || holds && alloc.HasWorkOf(a.job)
			if alloc.Job.CreateIndex < a.job.CreateIndex || !goesOn && alloc.Job.Version < a.job.Version {
				superseded[id] = alloc
			}
		}
		if !waits {
			return superseded
		}
	}

	live := maps.Clone(all)
	maps.DeleteFunc(live, func(_ string, alloc *structs.Allocation) bool {
		return alloc.TerminalStatus() || alloc.DeploymentStatus.IsCanary() || alloc.ClientStatus == structs.AllocClientStatusUnknown
	})
	newest := make(map[string]uint64, len(live))
	for _, alloc := range live {
		newest[alloc.Name] = max(newest[alloc.Name], alloc.Job.Version)
	}
	for id, alloc := range reconnecting {
		if newest[alloc.Name] > alloc.Job.Version {
			superseded[id] = alloc
		}
	}
	if a.gateHold {
		if previous := a.previousGroup(group.Name); previous != nil {
			return superseded.union(backAboveCount(previous.Count, reconnecting, live.difference(superseded), all))
		}
	}
	return superseded
}

// backAboveCount returns the allocations of reconnecting that are above the count beside
// the others of live, those that run: first those with an index above it, then those with
// an index that another one has, and the highest indexes first. One that is back and its
// replacement have one place, and the one of them that is better keeps it.
func backAboveCount(count int, reconnecting, live, all allocSet) allocSet {
	back, replaced := make(allocSet), make(allocSet)
	names := make(map[string]bool)
	taken := len(live)
	for id, alloc := range live {
		if _, ok := reconnecting[id]; !ok {
			names[alloc.Name] = true
			continue
		}
		if slices.ContainsFunc(replacementChain(alloc, all), func(next *structs.Allocation) bool { return live[next.ID] != nil }) {
			taken--
			replaced[id] = alloc
			continue
		}
		back[id] = alloc
	}

	order := back.stopOrder()
	rank := func(alloc *structs.Allocation) int {
		switch {
		case int(alloc.Index()) >= count:
			return 0
		case names[alloc.Name]:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(order, func(x, y *structs.Allocation) int { return rank(x) - rank(y) })
	above := make(allocSet)
	for _, alloc := range order[:min(len(order), max(0, taken-count))] {
		above[alloc.ID] = alloc
	}
	// Without the replacement, the one that is back would have the place again
	for id, alloc := range replaced {
		if !slices.ContainsFunc(replacementChain(alloc, all), func(next *structs.Allocation) bool { return live[next.ID] != nil && above[next.ID] == nil }) {
			above[id] = alloc
		}
	}
	return above
}

// versionBeforeGate returns the version of the job that runs while the current one
// waits for approval, and the versions that ran before it (structs.VersionBeforeGate).
// It is nil when the current version does not wait, or when no such version is stored
// any more.
func (s *GenericScheduler) versionBeforeGate(allocs []*structs.Allocation) (previous *structs.Job, before []*structs.Job, err error) {
	if s.job.Stopped() || !s.job.Gated {
		return nil, nil, nil
	}
	// In the first evaluation the deployment is still that of a version before
	if d := s.deployment; d != nil && d.JobCreateIndex == s.job.CreateIndex && d.JobVersion == s.job.Version && !d.WaitsForApproval() {
		return nil, nil, nil
	}
	versions, err := s.state.JobVersionsByID(nil, s.job.Namespace, s.job.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to look up the versions of job %q: %w", s.job.ID, err)
	}
	deployments, err := s.state.DeploymentsByJobID(nil, s.job.Namespace, s.job.ID, false)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to look up the deployments of job %q: %w", s.job.ID, err)
	}

	previous, before = structs.VersionBeforeGate(s.job, versions, deployments, allocs)
	return previous, before, nil
}

// previousJob returns the version of the job that runs in all while the gate
// holds. When it is not stored any more, it is the newest one that an allocation
// that is not stopped has. It is nil when there is none, or when it is stopped.
func (a *allocReconciler) previousJob() *structs.Job {
	if a.previous != nil {
		if a.previous.Stopped() {
			return nil
		}
		return a.previous
	}
	var previous *structs.Job
	for _, alloc := range a.existingAllocs {
		if !alloc.ServerTerminalStatus() && alloc.Job.CreateIndex == a.job.CreateIndex &&
			alloc.Job.Version < a.job.Version && (previous == nil || alloc.Job.Version > previous.Version) {
			previous = alloc.Job
		}
	}
	return previous
}

// previousGroup returns the group in the version that runs while the gate holds,
// nil when it does not have the group.
func (a *allocReconciler) previousGroup(name string) *structs.TaskGroup {
	previous := a.previousJob()
	if previous == nil {
		return nil
	}
	group := previous.LookupTaskGroup(name)
	if group == nil || a.previous != nil {
		return group
	}
	// The allocations have the version as it was when each was placed, so with
	// different counts after a scaling: the largest one
	for _, alloc := range a.existingAllocs {
		if !alloc.ServerTerminalStatus() && alloc.Job.CreateIndex == previous.CreateIndex && alloc.Job.Version == previous.Version {
			if tg := alloc.Job.LookupTaskGroup(name); tg != nil && tg.Count > group.Count {
				group = tg
			}
		}
	}
	return group
}

// leftBehind returns whether alloc has no place in group, that of the version that
// runs, or lost it before: an evaluation found the job stopped or without the group, or a
// version between that of alloc and this one did not have the index. A version whose
// rollout is under way has the allocations of the version before too.
func (a *allocReconciler) leftBehind(alloc *structs.Allocation, group *structs.TaskGroup) bool {
	index := int(alloc.Index())
	if group == nil || index >= group.Count || alloc.DesiredDescription == allocPlaceGone {
		return true
	}
	return slices.ContainsFunc(a.beforePrevious, func(job *structs.Job) bool {
		tg := job.LookupTaskGroup(alloc.TaskGroup)
		return job.Version > alloc.Job.Version && tg != nil && index >= tg.Count
	})
}

// leftSince returns whether alloc, one of all, has no place in the version that runs,
// which is newer: the user stopped the job, or removed the group, or lowered the count, and
// nothing ran between that and the version that waits. When a version ran after that,
// alloc is one of its own: no evaluation came before it was started again. Scaling
// lowers the count and keeps the version, so alloc may be of the version that runs.
func (a *allocReconciler) leftSince(alloc *structs.Allocation, all allocSet) bool {
	if a.previous == nil || a.previous.CreateIndex != alloc.Job.CreateIndex || a.previous.Version < alloc.Job.Version {
		return false
	}
	group := a.previous.LookupTaskGroup(alloc.TaskGroup)
	if a.previous.Version > alloc.Job.Version && (a.previous.Stop || group == nil) {
		return true
	}
	return group != nil && int(alloc.Index()) >= group.Count && len(filterByTerminal(all)) >= group.Count
}

// runningCount returns how many allocations the group has now. While the gate
// holds a lower count, the version before runs with its own.
func (a *allocReconciler) runningCount(group *structs.TaskGroup) int {
	if a.gateHold {
		if tg := a.previousGroup(group.Name); tg != nil {
			return max(group.Count, tg.Count)
		}
	}
	return group.Count
}

// runningLimit returns how many of the allocations that do not stop may run. That is
// count, which is without the stops that the gate holds, and at the gate not more than the
// version that runs has: what a higher count adds waits for the approval.
func (a *allocReconciler) runningLimit(group *structs.TaskGroup, count, heldStops int) int {
	if !a.gateHold || a.previousJob() == nil {
		return count
	}
	if previous := a.previousGroup(group.Name); previous != nil {
		return min(count, previous.Count-heldStops)
	}
	return min(count, -heldStops)
}

// unplaced returns the allocations that wait for a replacement: those that were
// stopped before, and those of stopping, which this plan stops. While the
// gate holds, only those that have a place in the version that runs do: the others
// are not missing, the user stopped or removed them, or scaled the group down.
func (a *allocReconciler) unplaced(group string, all, stopping allocSet) map[string]*structs.Allocation {
	unplaced := all.filterByUnplaced(a.job, stopping)
	if !a.gateHold {
		return unplaced
	}
	running := a.previousGroup(group)
	maps.DeleteFunc(unplaced, func(_ string, alloc *structs.Allocation) bool { return a.leftBehind(alloc, running) })
	return unplaced
}

// computeRemovedGroup reconciles a group that the job has no more, while the gate
// holds: the version before keeps running with it, so what is lost, failed or
// migrates is replaced. Nothing is updated, and the group gets no state in the
// deployment. When the version before does not have the group either, what an earlier
// one left of it runs on, but for the allocations that are marked to migrate: they are
// stopped, and nothing replaces them.
func (a *allocReconciler) computeRemovedGroup(groupName string, all allocSet, desiredChanges *structs.DesiredUpdates) {
	previous := a.previousGroup(groupName)
	if previous == nil {
		leaving := maps.Clone(all)
		maps.DeleteFunc(leaving, func(_ string, alloc *structs.Allocation) bool {
			return alloc.ServerTerminalStatus() || !alloc.DesiredTransition.ShouldMigrate()
		})
		desiredChanges.Stop += a.filterAndStopAll(leaving)
		desiredChanges.Ignore += uint64(len(all) - len(leaving))
		return
	}
	d := *a.deployment
	d.TaskGroups = map[string]*structs.DeploymentState{groupName: {}}
	removed := *a
	removed.deployment = &d
	removed.allocUpdateFn = allocUpdateFnKeep
	removed.computeTaskGroup(previous, all, desiredChanges)
}

// allocUpdateFnKeep leaves every allocation as it is.
func allocUpdateFnKeep(*structs.Allocation, *structs.Job, *structs.TaskGroup) (ignore, destructive bool, updated *structs.Allocation) {
	return true, false, nil
}

// keepPreviousVersions marks the replacements among places to keep the job
// version of the allocation they replace. A placement that replaces nothing
// is not placed while the gate holds.
func keepPreviousVersions(places []allocPlaceResult) {
	for i := range places {
		if places[i].previousAlloc != nil {
			places[i].keepPreviousVersion = true
		}
	}
}

// holdAboveCount leaves out the replacements of lost allocations, and those of an earlier
// evaluation, for which the version that runs has no room: its count has room for so many.
// They are placed with the version that waits.
func holdAboveCount(places []allocPlaceResult, room int) {
	for i := range places {
		p := &places[i]
		if !p.lost && !p.unplaced {
			continue
		}
		if room <= 0 {
			p.lost, p.unplaced = false, false
		}
		room--
	}
}
