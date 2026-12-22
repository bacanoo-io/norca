// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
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
	if c := tasksUpdated(newJob, existing.Job, newTG.Name); c.modified {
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

// outdated reports whether alloc runs a version older than the one of the
// job, so that it does not reconnect. While the gate holds, the version
// before keeps running, and its allocations reconnect.
func (a *allocReconciler) outdated(alloc *structs.Allocation) bool {
	return !a.gateHold &&
		(alloc.Job.Version < a.job.Version || alloc.Job.CreateIndex < a.job.CreateIndex)
}

// previousJob returns the version of the job that runs in all while the gate
// holds: the newest one before the job. It is nil when there is none.
func (a *allocReconciler) previousJob(all allocSet) *structs.Job {
	var previous *structs.Job
	for _, alloc := range all.nameOrder() {
		if alloc.Job.CreateIndex == a.job.CreateIndex && alloc.Job.JobModifyIndex < a.job.JobModifyIndex &&
			(previous == nil || alloc.Job.JobModifyIndex > previous.JobModifyIndex) {
			previous = alloc.Job
		}
	}
	return previous
}

// runningCount returns how many allocations the group has now. While the gate
// holds a lower count, the version before runs with its own.
func (a *allocReconciler) runningCount(group *structs.TaskGroup, all allocSet) int {
	if !a.gateHold {
		return group.Count
	}
	if previous := a.previousJob(all); previous != nil {
		if tg := previous.LookupTaskGroup(group.Name); tg != nil {
			return max(group.Count, tg.Count)
		}
	}
	return group.Count
}

// computeRemovedGroup reconciles a group that the job has no more, while the gate
// holds: the version before keeps running with it, so what is lost, failed or
// migrates is replaced. Nothing is updated, and the group gets no state in the
// deployment.
func (a *allocReconciler) computeRemovedGroup(groupName string, all allocSet, desiredChanges *structs.DesiredUpdates) {
	previous := a.previousJob(all)
	if previous == nil || previous.LookupTaskGroup(groupName) == nil {
		desiredChanges.Ignore += uint64(len(all))
		return
	}
	d := *a.deployment
	d.TaskGroups = map[string]*structs.DeploymentState{groupName: {}}
	removed := *a
	removed.deployment = &d
	removed.allocUpdateFn = allocUpdateFnKeep
	removed.computeTaskGroup(previous.LookupTaskGroup(groupName), all, desiredChanges)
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
