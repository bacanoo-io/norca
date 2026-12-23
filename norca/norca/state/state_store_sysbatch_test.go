// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A sysbatch job has the status dead when all its allocations have ended and no evaluation
// is left, and keeps it until a new version is registered. The summary of its parent
// follows.
func TestStateStore_SysBatchFinished(t *testing.T) {
	ci.Parallel(t)
	store, index := TestStateStore(t), uint64(10)
	next := func() uint64 { index++; return index }
	parent := mock.SystemBatchJob()
	parent.ParameterizedJob = &structs.ParameterizedJobConfig{}
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, parent))
	job := mock.SystemBatchJob()
	job.ParentID, job.Status = parent.ID, structs.JobStatusDead // as the request says
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))

	status := func(want string) {
		t.Helper()
		got, err := store.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.Eq(t, want, got.Status)
		summary, err := store.JobSummaryByID(nil, parent.Namespace, parent.ID)
		must.NoError(t, err)
		children := map[string]int64{structs.JobStatusPending: 0, structs.JobStatusRunning: 0, structs.JobStatusDead: 0}
		children[want] = 1
		must.Eq(t, children, map[string]int64{structs.JobStatusPending: summary.Children.Pending,
			structs.JobStatusRunning: summary.Children.Running, structs.JobStatusDead: summary.Children.Dead})
	}
	evaluate := func(eval *structs.Evaluation, status string) *structs.Evaluation {
		if eval == nil {
			eval = mock.Eval()
			eval.JobID, eval.Type = job.ID, job.Type
		}
		eval = eval.Copy()
		eval.Status = status
		must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, next(), []*structs.Evaluation{eval}))
		return eval
	}
	run := func() *structs.Allocation {
		alloc := mock.SysBatchAlloc()
		alloc.Job, alloc.JobID = job, job.ID
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), []*structs.Allocation{alloc}))
		return alloc
	}
	end := func(alloc *structs.Allocation) {
		alloc = alloc.Copy()
		alloc.ClientStatus = structs.AllocClientStatusFailed
		must.NoError(t, store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, next(), []*structs.Allocation{alloc}))
	}

	status(structs.JobStatusPending)
	first := evaluate(nil, structs.EvalStatusPending)
	alloc := run()
	status(structs.JobStatusRunning)
	blocked := evaluate(nil, structs.EvalStatusBlocked)
	first = evaluate(first, structs.EvalStatusFailed)
	end(alloc)
	status(structs.JobStatusPending) // it waits for a place
	evaluate(blocked, structs.EvalStatusCancelled)
	status(structs.JobStatusDead)

	later := evaluate(nil, structs.EvalStatusPending)
	status(structs.JobStatusDead)
	evaluate(later, structs.EvalStatusComplete)
	must.NoError(t, store.UpdateJobStability(next(), job.Namespace, job.ID, 0, true))
	status(structs.JobStatusDead)
	must.NoError(t, store.DeleteEval(next(), []string{first.ID, later.ID, blocked.ID}, []string{alloc.ID}, false))
	status(structs.JobStatusDead)

	job = job.Copy()
	job.Meta = map[string]string{"version": "2"}
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))
	status(structs.JobStatusPending)
	first = evaluate(nil, structs.EvalStatusPending)
	alloc = run()
	evaluate(first, structs.EvalStatusComplete)
	status(structs.JobStatusRunning)
	end(alloc)
	status(structs.JobStatusDead)

	// Stopping a finished job does not make it wait
	job = job.Copy()
	job.Stop = true
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))
	status(structs.JobStatusDead)
}
