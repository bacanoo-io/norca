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
// False / DeploymentFailed after a failure after the approval. While one
// still waits or runs, the condition stays. It reports whether it changed
// the release. ws, when not nil, watches the deployments of the jobs.
func refreshReleaseReady(ws memdb.WatchSet, store *state.StateStore, rel *structs.Release, now time.Time) (bool, error) {
	if rel == nil || rel.Status == nil {
		return false, nil
	}
	ready := rel.Status.Condition(structs.ReleaseConditionReady)
	if ready == nil || ready.Reason != structs.ReleaseReadyAwaitingApproval {
		return false, nil
	}

	var waiting, rejected, failed []string
	for _, ref := range rel.Status.Resources {
		if ref == nil || ref.Type != structs.ReleaseResourceJob || ref.Hook != "" {
			continue
		}
		d, err := deploymentOfJobVersion(ws, store, ref.Namespace, ref.Name, ref.Version)
		if err != nil {
			return false, err
		}
		if d == nil {
			continue
		}
		name := fmt.Sprintf("deployment %s of job %s/%s", d.ID, ref.Namespace, ref.Name)
		switch {
		case d.Active():
			waiting = append(waiting, name)
		case d.Status == structs.DeploymentStatusSuccessful:
		case d.Gate != nil && d.Gate.Decision == structs.DeploymentGateRejected:
			rejected = append(rejected, name+" was rejected")
		default:
			failed = append(failed, fmt.Sprintf("%s %s: %s", name, d.Status, d.StatusDescription))
		}
	}

	switch {
	case len(rejected) > 0:
		rel.Status.SetCondition(structs.ReleaseConditionReady, structs.ReleaseConditionFalse, structs.ReleaseReadyRejected,
			strings.Join(append(rejected, failed...), "; "), now)
	case len(failed) > 0:
		rel.Status.SetCondition(structs.ReleaseConditionReady, structs.ReleaseConditionFalse, structs.ReleaseReadyDeploymentFailed,
			strings.Join(failed, "; "), now)
	case len(waiting) > 0:
		return false, nil
	default:
		rel.Status.SetCondition(structs.ReleaseConditionReady, structs.ReleaseConditionTrue, structs.ReleaseReadyDeployed, "", now)
	}
	return true, nil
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
