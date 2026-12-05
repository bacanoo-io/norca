// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Releases and the approval gate of jobs (Norca). A release operation whose
// job ends at a gated pending deployment ends there: the release is
// Deployed, with the Ready condition Unknown / AwaitingApproval. Nothing of
// the operation continues after it; the Ready condition follows the
// deployment when the release is read or checked for drift. Post hooks
// would run before the deployment, so a pack can't have them together with
// a gated job.

// awaitingApprovalMessage is the part of the message of the Ready condition
// for one deployment that waits for approval.
func awaitingApprovalMessage(namespace, jobID, deploymentID string) string {
	return fmt.Sprintf("deployment %s of job %s/%s waits for approval (norca deployment run %s)",
		deploymentID, namespace, jobID, deploymentID)
}

// refreshReleaseReady moves the Ready condition of a release whose operation
// ended at an approval gate as the deployments of its jobs went on: True /
// Deployed once each of them succeeded, False / Rejected after a rejection,
// False / DeploymentFailed after a failure after the approval, False /
// Superseded when a newer version cancelled one (review finding M8), and
// Unknown / AwaitingApproval while one waits for approval or runs after it.
// A version that waits for approval but has nothing to hold (count 0 and
// nothing running) is no wait: the release is True / Deployed with a
// message that nothing waits, and it waits again when a scale up of the
// version creates the deployment to approve (re-review finding N1); so a
// ready release is looked at again while a job of it is at a marked
// version. It reports whether it changed the release, and the highest
// modify index of the jobs, their deployments and evaluations it read, for
// a blocking read (re-review finding N7); 0 for a release it leaves alone.
// ws, when not nil, watches them. The blocking read answers with the
// maximum of that index and the index of the release object, which never
// goes back: a change of Ready that the read reports is written to the
// object by the drift check within its interval (5 minutes), at an index
// above every index read before, long before the garbage collector may
// remove a deployment or an evaluation it read (their thresholds are an
// hour or more).
func refreshReleaseReady(ws memdb.WatchSet, store *state.StateStore, rel *structs.Release, now time.Time) (bool, uint64, error) {
	if rel == nil || rel.Status == nil {
		return false, 0, nil
	}
	ready := rel.Status.Condition(structs.ReleaseConditionReady)
	if ready == nil {
		return false, 0, nil
	}
	awaiting := ready.Reason == structs.ReleaseReadyAwaitingApproval
	deployed := ready.Status == structs.ReleaseConditionTrue && ready.Reason == structs.ReleaseReadyDeployed
	if !awaiting && !deployed {
		return false, 0, nil
	}

	// An ordinary ready release, none of whose jobs is at a marked version
	// and whose Ready does not say that nothing waits, is left as it is,
	// without watching its jobs and deployments: a blocking read of it keeps
	// the index of its object (re-review finding R2). A job does not become
	// marked at the version the release recorded: only a registration marks,
	// and it makes a new version.
	if deployed && ready.Message == "" {
		marked, err := releaseHasMarkedJob(store, rel)
		if err != nil || !marked {
			return false, 0, err
		}
	}

	var index uint64
	var marked bool
	var waiting, rejected, failed, superseded, idle []string
	for _, ref := range rel.Status.Resources {
		if ref == nil || ref.Type != structs.ReleaseResourceJob || ref.Hook != "" {
			continue
		}
		job, err := store.JobByID(ws, ref.Namespace, ref.Name)
		if err != nil {
			return false, 0, err
		}
		if job != nil {
			index = max(index, job.ModifyIndex)
			marked = marked || job.Version == ref.Version && job.Gated
		}
		d, dIndex, err := deploymentOfJobVersion(ws, store, ref.Namespace, ref.Name, ref.Version)
		if err != nil {
			return false, 0, err
		}
		index = max(index, dIndex)
		if d == nil {
			state, msg, eIndex, err := missingDeploymentState(ws, store, ref, job)
			if err != nil {
				return false, 0, err
			}
			index = max(index, eIndex)
			switch state {
			case missingWaits:
				waiting = append(waiting, msg)
			case missingGone:
				failed = append(failed, msg)
			case missingIdle:
				idle = append(idle, msg)
			}
			continue
		}
		name := fmt.Sprintf("deployment %s of job %s/%s", d.ID, ref.Namespace, ref.Name)
		switch {
		case d.WaitsForApproval():
			waiting = append(waiting, awaitingApprovalMessage(ref.Namespace, ref.Name, d.ID))
		case d.Active():
			waiting = append(waiting, name+" was approved and runs")
		case d.Status == structs.DeploymentStatusSuccessful:
		case d.Gate != nil && d.Gate.Decision == structs.DeploymentGateRejected:
			rejected = append(rejected, name+" was rejected")
		case d.Status == structs.DeploymentStatusCancelled:
			superseded = append(superseded, name+" was cancelled: the version was replaced by a newer version")
		default:
			failed = append(failed, fmt.Sprintf("%s %s: %s", name, d.Status, d.StatusDescription))
		}
	}
	// A ready release without a job at a marked version stays as it is.
	if deployed && !marked {
		return false, index, nil
	}

	status, reason, msg := structs.ReleaseConditionTrue, structs.ReleaseReadyDeployed, ""
	switch {
	case len(rejected) > 0:
		status, reason, msg = structs.ReleaseConditionFalse, structs.ReleaseReadyRejected,
			strings.Join(append(append(rejected, failed...), superseded...), "; ")
	case len(failed) > 0:
		status, reason, msg = structs.ReleaseConditionFalse, structs.ReleaseReadyDeploymentFailed,
			strings.Join(append(failed, superseded...), "; ")
	case len(superseded) > 0:
		status, reason, msg = structs.ReleaseConditionFalse, structs.ReleaseReadySuperseded, strings.Join(superseded, "; ")
	case len(waiting) > 0:
		status, reason, msg = structs.ReleaseConditionUnknown, structs.ReleaseReadyAwaitingApproval, strings.Join(waiting, "; ")
	case len(idle) > 0:
		msg = "nothing waits for approval: " + strings.Join(idle, "; ")
	}
	if ready.Status == status && ready.Reason == reason && ready.Message == msg {
		return false, index, nil
	}
	rel.Status.SetCondition(structs.ReleaseConditionReady, status, reason, msg, now)
	return true, index, nil
}

// releaseHasMarkedJob reports whether a job of the release is still at the
// version the release recorded and that version is marked gated.
func releaseHasMarkedJob(store *state.StateStore, rel *structs.Release) (bool, error) {
	for _, ref := range rel.Status.Resources {
		if ref == nil || ref.Type != structs.ReleaseResourceJob || ref.Hook != "" {
			continue
		}
		job, err := store.JobByID(nil, ref.Namespace, ref.Name)
		if err != nil {
			return false, err
		}
		if job != nil && job.Version == ref.Version && job.Gated {
			return true, nil
		}
	}
	return false, nil
}

// The states of a job of a release whose version has no deployment.
const (
	missingDone  = iota // nothing to wait for: the job needs no deployment, or it ran
	missingWaits        // the version still waits for approval
	missingGone         // the version that waited is no longer the job's
	missingIdle         // the version waits for approval but holds nothing
)

// missingDeploymentState tells what a job version without a deployment
// means for the Ready condition (review finding M7); job is the job as it
// is now. The deployment is missing before the scheduler created it and
// after the garbage collector removed it:
//   - the job is still at the version and marked gated: it waits until the
//     first evaluation of the version ran; after it, the version has nothing
//     to hold (count 0 and nothing running, re-review finding N1), as a
//     version that changes allocations gets a pending deployment, which is
//     not collected while it waits;
//   - the job is at the version without the mark: approved, or a version
//     that needs no deployment: nothing to wait for;
//   - the job moved on from a version that was marked: the version that
//     waited does not run, whether it was rejected, replaced or failed,
//     which can no longer be told; it is not ready.
//
// A job of the release without a gate (a batch job the garbage collector
// removed, a job changed outside the release) is nothing to wait for here;
// drift reports a job that changed. The index is the highest modify index
// of the evaluations it read.
func missingDeploymentState(ws memdb.WatchSet, store *state.StateStore, ref *structs.ReleaseResourceRef,
	job *structs.Job) (int, string, uint64, error) {

	if job != nil && job.Version == ref.Version {
		if !job.Gated {
			return missingDone, "", 0, nil
		}
		pending, index, err := gatedEvalPendingIndex(ws, store, job)
		if err != nil {
			return missingDone, "", 0, err
		}
		if pending {
			return missingWaits, fmt.Sprintf("version %d of job %s/%s waits for approval (norca deployment run, once its deployment is created)",
				ref.Version, ref.Namespace, ref.Name), index, nil
		}
		return missingIdle, fmt.Sprintf("version %d of job %s/%s places no allocation; a scale up of it waits for approval",
			ref.Version, ref.Namespace, ref.Name), index, nil
	}
	version, err := store.JobByIDAndVersion(ws, ref.Namespace, ref.Name, ref.Version)
	if err != nil {
		return missingDone, "", 0, err
	}
	if version == nil || !version.Gated {
		return missingDone, "", 0, nil
	}
	return missingGone, fmt.Sprintf("the deployment of version %d of job %s/%s is gone, and the job no longer runs that version",
		ref.Version, ref.Namespace, ref.Name), 0, nil
}

// noteGatedJobs records, for an operation that does not wait for the
// deployments, the jobs whose registered version waits for approval
// (review finding M9): the release says so in its Ready condition, and then
// follows the deployments as one that waited.
func (op *releaseOp) noteGatedJobs(jobs []*registeredJob) error {
	store := op.m.srv.State()
	for _, j := range jobs {
		job, err := store.JobByID(nil, j.namespace, j.id)
		if err != nil {
			return err
		}
		if job != nil && job.Gated {
			op.awaitingApproval = append(op.awaitingApproval, fmt.Sprintf(
				"version %d of job %s/%s waits for approval (norca deployment run, once its deployment is created)",
				job.Version, j.namespace, j.id))
		}
	}
	return nil
}

// deploymentOfJobVersion returns the newest deployment of a version of a
// job, nil when it has none, and the highest modify index of the
// deployments of the job.
func deploymentOfJobVersion(ws memdb.WatchSet, store *state.StateStore, namespace, jobID string, version uint64) (*structs.Deployment, uint64, error) {
	deployments, err := store.DeploymentsByJobID(ws, namespace, jobID, true)
	if err != nil {
		return nil, 0, err
	}
	var out *structs.Deployment
	var index uint64
	for _, d := range deployments {
		index = max(index, d.ModifyIndex)
		if d.JobVersion == version && (out == nil || d.CreateIndex > out.CreateIndex) {
			out = d
		}
	}
	return out, index, nil
}

// checkReleaseGate refuses a pack that has a gated job and a post-install or
// post-upgrade hook: the operation ends at the gate, before the deployment
// the post hooks would follow. A job is gated when its spec has the gate or
// the job in the cluster has it, as removing the gate waits for approval
// too. Pre hooks run before the gate and are allowed.
func checkReleaseGate(snap *state.StateSnapshot, resources []*structs.ReleaseResource) error {
	var gated, post []string
	for _, res := range resources {
		if res == nil || res.Type != structs.ReleaseResourceJob || res.Job == nil {
			continue
		}
		if res.IsHook() {
			for _, phase := range []string{structs.ReleaseHookPostInstall, structs.ReleaseHookPostUpgrade} {
				if res.HasHookPhase(phase) {
					post = append(post, fmt.Sprintf("the %s hook job %q", phase, res.Job.ID))
				}
			}
			continue
		}
		isGated := res.Job.HasApprovalGate()
		if !isGated {
			live, err := snap.JobByID(nil, res.Job.Namespace, res.Job.ID)
			if err != nil {
				return err
			}
			isGated = live.HasApprovalGate()
		}
		if isGated {
			gated = append(gated, fmt.Sprintf("%q", res.Job.ID))
		}
	}
	if len(gated) == 0 || len(post) == 0 {
		return nil
	}
	return structs.NewErrRPCCodedf(http.StatusBadRequest,
		"the pack has the gated job %s and %s: a release operation ends at the approval gate of a job, before its deployment, "+
			"so post hooks can't follow it; remove the hook or the gate",
		strings.Join(gated, ", "), strings.Join(post, ", "))
}
