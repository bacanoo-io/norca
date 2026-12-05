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
// outside the deployment, so that the previous version keeps running. A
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
	if dry.result.deployment == nil && !dry.result.changesAllocations() {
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

// changesAllocations reports whether the results place, update or stop
// allocations for the job version itself: replacements of lost, failed or
// migrating allocations and their stops are not changes of the version.
func (r *reconcileResults) changesAllocations() bool {
	if len(r.destructiveUpdate) > 0 || len(r.inplaceUpdate) > 0 {
		return true
	}
	for _, p := range r.place {
		if p.previousAlloc == nil {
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
