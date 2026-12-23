// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// An allocation of a batch job finished while its client was away, so what was placed for
// it is stopped. When the client of that one is down it does not report the end: it is
// lost at once. On a client that is up it is only asked to stop.
func TestBatchSched_StopOnDownNode(t *testing.T) {
	ci.Parallel(t)
	for status, expected := range map[string]string{
		structs.NodeStatusReady: structs.AllocClientStatusRunning,
		structs.NodeStatusDown:  structs.AllocClientStatusLost,
	} {
		t.Run(status, func(t *testing.T) {
			h := NewHarness(t)
			back, other := mock.Node(), mock.Node()
			other.Status = status
			for _, node := range []*structs.Node{back, other} {
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
			}

			now := time.Now()
			job := rvJob(1, rvMaxDisconnect(time.Hour))
			job.Type = structs.JobTypeBatch
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
			done := rvAlloc(job, 0, rvUnknownSince(now.Add(-time.Minute)), func(a *structs.Allocation) {
				a.NodeID, a.ClientStatus = back.ID, structs.AllocClientStatusComplete
				a.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, StartedAt: now.Add(-time.Hour), FinishedAt: now}}
			})
			next := rvAlloc(job, 0, func(a *structs.Allocation) { a.NodeID = other.ID })
			done.NextAllocation, next.PreviousAllocation = next.ID, done.ID
			must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{done, next}))

			eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, JobID: job.ID,
				TriggeredBy: structs.EvalTriggerNodeUpdate, Status: structs.EvalStatusPending}
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
			must.NoError(t, h.Process(NewBatchScheduler, eval))

			must.Len(t, 1, h.Plans)
			must.MapEmpty(t, h.Plans[0].NodeAllocation)
			stopped, err := h.State.AllocByID(nil, next.ID)
			must.NoError(t, err)
			must.Eq(t, structs.AllocDesiredStatusStop, stopped.DesiredStatus)
			must.Eq(t, allocReconnected, stopped.DesiredDescription)
			must.Eq(t, expected, stopped.ClientStatus)
		})
	}
}
