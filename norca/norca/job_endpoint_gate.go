// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// gatedVersion reports whether a version registered from job is gated
// (Job.Gated): its deployment waits for an operator's approval. A version is
// gated when the submitted job or the stored one (existing) has the approval
// gate, so that turning the gate off waits for approval too. It is not gated
// when the submitted spec equals a stable version of the job: a release
// rollback, the restore of a failed atomic release operation and the heal of
// a GitOps controller bring back a version that already ran, and none of
// them needs a flag in the request that any caller could set.
func gatedVersion(snap *state.StateSnapshot, existing, job *structs.Job) (bool, error) {
	if !job.HasApprovalGate() && !existing.HasApprovalGate() {
		return false, nil
	}
	if existing == nil {
		return true, nil
	}
	versions, err := snap.JobVersionsByID(nil, job.Namespace, job.ID)
	if err != nil {
		return false, err
	}
	// A version counts when its deployment succeeded and it is not marked:
	// one marked stable by hand before its gate was approved still carries
	// the mark (review finding I2), as the approval consumes it.
	for _, v := range versions {
		if v.Stable && !v.Gated && sameJobSpec(v, job) {
			return false, nil
		}
	}
	return true, nil
}

// evalsByJob reads the evaluations of a job (a state store or a snapshot).
type evalsByJob interface {
	EvalsByJob(ws memdb.WatchSet, namespace, jobID string) ([]*structs.Evaluation, error)
}

// gatedEvalPending reports whether an evaluation that can create the gated
// deployment of the current version of the job has not run yet: the one of
// its registration, of a scaling of it, or the follow-up of a failed one
// (re-review findings N1 and R3). Until then the scheduler has not decided
// whether the version waits for approval. Other evaluations (a node update,
// an allocation stop, Job.Evaluate) do not count.
func gatedEvalPending(store evalsByJob, job *structs.Job) (bool, error) {
	pending, _, err := gatedEvalPendingIndex(nil, store, job)
	return pending, err
}

// gatedEvalPendingIndex is gatedEvalPending that also returns the highest
// modify index of the evaluations of the job; ws, when not nil, watches
// them.
func gatedEvalPendingIndex(ws memdb.WatchSet, store evalsByJob, job *structs.Job) (bool, uint64, error) {
	evals, err := store.EvalsByJob(ws, job.Namespace, job.ID)
	if err != nil {
		return false, 0, err
	}
	pending := false
	var index uint64
	for _, e := range evals {
		index = max(index, e.ModifyIndex)
		if !e.TerminalStatus() && createsGatedDeployment(e, job) {
			pending = true
		}
	}
	return pending, index, nil
}

// createsGatedDeployment reports whether the evaluation is one that can
// create the gated deployment of the job version: its registration (the
// evaluation has the job modify index of the version), a scaling of it (a
// scaling keeps the job modify index of the version; its evaluation has the
// index of the scaling), or the follow-up of a failed one.
func createsGatedDeployment(e *structs.Evaluation, job *structs.Job) bool {
	switch e.TriggeredBy {
	case structs.EvalTriggerJobRegister:
		return e.JobModifyIndex == job.JobModifyIndex
	case structs.EvalTriggerScaling, structs.EvalTriggerFailedFollowUp:
		return e.JobModifyIndex >= job.JobModifyIndex
	default:
		return false
	}
}

// sameJobSpec reports whether job has the spec of the stored version: the
// fields SpecChanged compares, without the token that registered either.
func sameJobSpec(stored, job *structs.Job) bool {
	c := job.Copy()
	c.NomadTokenID = stored.NomadTokenID
	return !stored.SpecChanged(c)
}
