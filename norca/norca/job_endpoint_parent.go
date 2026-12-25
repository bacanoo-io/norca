// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// keepJobParent gives a job that is sent without a parent the parent that the stored job with
// its ID has. The HTTP API leaves the parent out of what it sends to the servers, so a launch
// that is sent back as it was read would become a job of its own otherwise: with another
// workload identity, and gone from the launches of its parent. It runs before the admission
// controllers, which look at the parent.
func (j *Job) keepJobParent(namespace string, job *structs.Job) error {
	if job == nil || job.ParentID != "" {
		return nil
	}
	existing, err := j.srv.State().JobByID(nil, namespace, job.ID)
	if err != nil || existing == nil {
		return err
	}
	job.ParentID = existing.ParentID
	return nil
}

// checkJobParent refuses a registration that sets the parent of a job
// (review finding JOG-7). The parent decides the workload identity of the
// job's allocations and the ACL policies bound to them, so only the servers
// set it, when they dispatch a parameterized job or launch a periodic one;
// those paths write the child through Raft, not through Job.Register. A new
// version of an existing child (an update, a revert, a scaling) keeps the
// parent the child has. Refused rather than cleared: a cleared parent would
// silently give the job another identity than the one the caller sent.
//
// What was dispatched has the payload and the meta of its dispatch, which a job file does not
// have: it is dispatched again instead.
func checkJobParent(job, existing *structs.Job) error {
	if job.ParentID == "" {
		return nil
	}
	if existing == nil || existing.ParentID != job.ParentID {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the parent of job %q can't be set: only the servers set it when they dispatch or launch a child job", job.ID)
	}
	if existing.Dispatched && !job.Dispatched {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"job %q was dispatched and can't be registered as a job of its own: dispatch %q again", job.ID, job.ParentID)
	}
	return nil
}
