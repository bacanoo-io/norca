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
// Superseded when a newer version cancelled one (review finding M8). While
// one still waits or runs, the condition stays. It reports whether it
// changed the release. ws, when not nil, watches the deployments and the
// jobs.
func refreshReleaseReady(ws memdb.WatchSet, store *state.StateStore, rel *structs.Release, now time.Time) (bool, error) {
	if !releaseAwaitsApproval(rel) {
		return false, nil
	}

	var waiting, rejected, failed, superseded []string
	for _, ref := range rel.Status.Resources {
		if ref == nil || ref.Type != structs.ReleaseResourceJob || ref.Hook != "" {
			continue
		}
		d, err := deploymentOfJobVersion(ws, store, ref.Namespace, ref.Name, ref.Version)
		if err != nil {
			return false, err
		}
		if d == nil {
			state, msg, err := missingDeploymentState(ws, store, ref)
			if err != nil {
				return false, err
			}
			switch state {
			case missingWaits:
				waiting = append(waiting, msg)
			case missingGone:
				failed = append(failed, msg)
			}
			continue
		}
		name := fmt.Sprintf("deployment %s of job %s/%s", d.ID, ref.Namespace, ref.Name)
		switch {
		case d.Active():
			waiting = append(waiting, name)
		case d.Status == structs.DeploymentStatusSuccessful:
		case d.Gate != nil && d.Gate.Decision == structs.DeploymentGateRejected:
			rejected = append(rejected, name+" was rejected")
		case d.Status == structs.DeploymentStatusCancelled:
			superseded = append(superseded, name+" was cancelled: the version was replaced by a newer version")
		default:
			failed = append(failed, fmt.Sprintf("%s %s: %s", name, d.Status, d.StatusDescription))
		}
	}

	switch {
	case len(rejected) > 0:
		rel.Status.SetCondition(structs.ReleaseConditionReady, structs.ReleaseConditionFalse, structs.ReleaseReadyRejected,
			strings.Join(append(append(rejected, failed...), superseded...), "; "), now)
	case len(failed) > 0:
		rel.Status.SetCondition(structs.ReleaseConditionReady, structs.ReleaseConditionFalse, structs.ReleaseReadyDeploymentFailed,
			strings.Join(append(failed, superseded...), "; "), now)
	case len(superseded) > 0:
		rel.Status.SetCondition(structs.ReleaseConditionReady, structs.ReleaseConditionFalse, structs.ReleaseReadySuperseded,
			strings.Join(superseded, "; "), now)
	case len(waiting) > 0:
		return false, nil
	default:
		rel.Status.SetCondition(structs.ReleaseConditionReady, structs.ReleaseConditionTrue, structs.ReleaseReadyDeployed, "", now)
	}
	return true, nil
}

// releaseAwaitsApproval reports whether the Ready condition of the release
// says that it waits for approval.
func releaseAwaitsApproval(rel *structs.Release) bool {
	if rel == nil || rel.Status == nil {
		return false
	}
	ready := rel.Status.Condition(structs.ReleaseConditionReady)
	return ready != nil && ready.Reason == structs.ReleaseReadyAwaitingApproval
}

// The states of a job of a release whose version has no deployment.
const (
	missingDone  = iota // nothing to wait for: the job needs no deployment, or it ran
	missingWaits        // the version still waits for approval
	missingGone         // the version that waited is no longer the job's
)

// missingDeploymentState tells what a job version without a deployment
// means for the Ready condition (review finding M7). The deployment is
// missing before the scheduler created it (an operation that did not wait)
// and after the garbage collector removed it:
//   - the job is still at the version and marked gated: it still waits,
//     as only the approval clears the mark;
//   - the job is at the version without the mark: approved, or a version
//     that needs no deployment: nothing to wait for;
//   - the job moved on from a version that was marked: the version that
//     waited does not run, whether it was rejected, replaced or failed,
//     which can no longer be told; it is not ready.
//
// A job of the release without a gate (a batch job the garbage collector
// removed, a job changed outside the release) is nothing to wait for here;
// drift reports a job that changed.
func missingDeploymentState(ws memdb.WatchSet, store *state.StateStore, ref *structs.ReleaseResourceRef) (int, string, error) {
	job, err := store.JobByID(ws, ref.Namespace, ref.Name)
	if err != nil {
		return missingDone, "", err
	}
	if job != nil && job.Version == ref.Version {
		if job.Gated {
			return missingWaits, fmt.Sprintf("version %d of job %s/%s", ref.Version, ref.Namespace, ref.Name), nil
		}
		return missingDone, "", nil
	}
	version, err := store.JobByIDAndVersion(ws, ref.Namespace, ref.Name, ref.Version)
	if err != nil {
		return missingDone, "", err
	}
	if version == nil || !version.Gated {
		return missingDone, "", nil
	}
	return missingGone, fmt.Sprintf("the deployment of version %d of job %s/%s is gone, and the job no longer runs that version",
		ref.Version, ref.Namespace, ref.Name), nil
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
// job, nil when it has none.
func deploymentOfJobVersion(ws memdb.WatchSet, store *state.StateStore, namespace, jobID string, version uint64) (*structs.Deployment, error) {
	deployments, err := store.DeploymentsByJobID(ws, namespace, jobID, true)
	if err != nil {
		return nil, err
	}
	var out *structs.Deployment
	for _, d := range deployments {
		if d.JobVersion == version && (out == nil || d.CreateIndex > out.CreateIndex) {
			out = d
		}
	}
	return out, nil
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
