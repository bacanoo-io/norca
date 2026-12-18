// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"

	"github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// jobsByIDPrefixReader is the part of the state that finds the dispatched
// children of a job: the state store, or a snapshot of it.
type jobsByIDPrefixReader interface {
	JobsByIDPrefix(ws memdb.WatchSet, namespace, id string) (memdb.ResultIterator, error)
}

// dispatchedWithToken returns the child of a parameterized job that was
// dispatched with an idempotency token and is not garbage collected yet, or
// nil if there is none.
func dispatchedWithToken(store jobsByIDPrefixReader, ws memdb.WatchSet, namespace, parentID, token string) (*structs.Job, error) {
	iter, err := store.JobsByIDPrefix(ws, namespace, parentID)
	if err != nil {
		return nil, err
	}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		job := raw.(*structs.Job)
		if job.ParentID == parentID && job.DispatchIdempotencyToken == token {
			return job, nil
		}
	}
	return nil, nil
}

// dispatchTokenTakenError is the answer of the FSM to a dispatch whose
// idempotency token another dispatch took after the endpoint checked it:
// two dispatches with one token that ran at the same time. The endpoint
// answers with the job the other dispatch made.
type dispatchTokenTakenError struct {
	job *structs.Job
}

func (e *dispatchTokenTakenError) Error() string {
	return fmt.Sprintf("idempotency token already used by dispatched job %q", e.job.ID)
}

// checkDispatchToken is the check of the FSM that a dispatched job does not
// take an idempotency token that a child of the same job holds. The endpoint
// checks it on its snapshot; the FSM checks it again when the job is applied,
// so that of two dispatches with one token only the first makes a job.
func checkDispatchToken(store jobsByIDPrefixReader, job *structs.Job) error {
	if !job.Dispatched || job.DispatchIdempotencyToken == "" || job.ParentID == "" {
		return nil
	}
	existing, err := dispatchedWithToken(store, nil, job.Namespace, job.ParentID, job.DispatchIdempotencyToken)
	if err != nil {
		return err
	}
	if existing != nil && existing.ID != job.ID {
		return &dispatchTokenTakenError{job: existing}
	}
	return nil
}
