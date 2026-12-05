// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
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

// sameJobSpec reports whether job has the spec of the stored version: the
// fields SpecChanged compares, without the token that registered either.
func sameJobSpec(stored, job *structs.Job) bool {
	c := job.Copy()
	c.NomadTokenID = stored.NomadTokenID
	return !stored.SpecChanged(c)
}
