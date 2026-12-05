// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The approval gate (Norca). A gated job version (Job.Gated) that creates a
// deployment gets it in pending, with a gate, and the deployment holds the
// version until an operator approves it (Deployment.Run) or rejects it
// (Deployment.Fail). While it holds, nothing of the version is placed,
// stopped or updated; an allocation that is lost or failed is replaced, as
// a paused deployment replaces it, but with the job version of the
// allocation it replaces and outside the deployment, so that the previous
// version keeps running. A gated version that creates no deployment, one
// that touches no allocation, is not held.

// computeGateHold sets gateHold. With the deployment of the job's version
// known, the version is held while that deployment waits for approval.
// Without one, a gated version is held when it creates a deployment: a dry
// run of the reconciler, without the hold, tells, and the deployment is then
// created pending, before the groups are reconciled, so that the first
// evaluation of the version places nothing of it either.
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
	if dry.result.deployment == nil {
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
