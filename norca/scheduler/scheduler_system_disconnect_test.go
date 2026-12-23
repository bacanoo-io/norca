// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The client of a system job with two groups is gone. Each allocation becomes
// unknown, and an evaluation finds it expired at the end of the
// max_client_disconnect of its group: the node goes down only after the longest
// one, so nothing else evaluates the job in time.
func TestSystemSched_UnknownExpires(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		job     func() *structs.Job
		factory Factory
	}{
		{mock.SystemJob, NewSystemScheduler},
		{mock.SystemBatchJob, NewSysBatchScheduler},
	} {
		job := tc.job()
		t.Run(job.Type, func(t *testing.T) {
			job.TaskGroups[0].Name = "short"
			job.TaskGroups[0].MaxClientDisconnect = pointer.Of(time.Minute)
			long := job.TaskGroups[0].Copy()
			long.Name, long.MaxClientDisconnect = "long", pointer.Of(time.Hour)
			job.TaskGroups = append(job.TaskGroups, long)
			h, nodes, job := rvHarness(t, 1, job)

			allocs := map[string]*structs.Allocation{}
			for _, group := range []string{"short", "long"} {
				a := mock.SystemAlloc()
				a.Job, a.JobID, a.Namespace, a.NodeID = job, job.ID, job.Namespace, nodes[0].ID
				a.TaskGroup, a.Name = group, structs.AllocName(job.Name, group, 0)
				a.ClientStatus = structs.AllocClientStatusRunning
				allocs[group] = a
			}
			rvUpsert(t, h, allocs["short"], allocs["long"])
			must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
				structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
			stored := func(group string) *structs.Allocation {
				a, err := h.State.AllocByID(nil, allocs[group].ID)
				must.NoError(t, err)
				return a
			}
			process := func(eval *structs.Evaluation) {
				must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
				must.NoError(t, h.Process(tc.factory, eval))
				must.Eq(t, structs.EvalStatusComplete, h.Evals[len(h.Evals)-1].Status)
			}

			process(&structs.Evaluation{
				ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: job.Type, JobID: job.ID,
				TriggeredBy: structs.EvalTriggerNodeUpdate, NodeID: nodes[0].ID, Status: structs.EvalStatusPending,
			})
			must.Len(t, 2, h.CreateEvals)
			followups := map[string]*structs.Evaluation{}
			for _, eval := range h.CreateEvals {
				must.Eq(t, structs.EvalTriggerMaxDisconnectTimeout, eval.TriggeredBy)
				must.Eq(t, job.Type, eval.Type)
				followups[eval.ID] = eval
			}
			for _, group := range []string{"short", "long"} {
				a := stored(group)
				must.Eq(t, structs.AllocClientStatusUnknown, a.ClientStatus)
				must.MapContainsKey(t, followups, a.FollowupEvalID)
				must.True(t, a.Expired(followups[a.FollowupEvalID].WaitUntil))
				must.False(t, a.Expired(followups[a.FollowupEvalID].WaitUntil.Add(-time.Second)))
			}

			process(followups[stored("short").FollowupEvalID])
			must.Eq(t, structs.AllocClientStatusLost, stored("short").ClientStatus)
			must.Eq(t, structs.AllocDesiredStatusStop, stored("short").DesiredStatus)
			must.Eq(t, structs.AllocClientStatusUnknown, stored("long").ClientStatus)
			must.Len(t, 2, h.CreateEvals)

			process(followups[stored("long").FollowupEvalID])
			must.Eq(t, structs.AllocClientStatusLost, stored("long").ClientStatus)
		})
	}
}

// An unknown allocation that was stopped is lost when its time is over, like one
// that was not.
func TestSystemSched_StoppedUnknownExpires(t *testing.T) {
	ci.Parallel(t)
	job := mock.SystemJob()
	job.TaskGroups[0].MaxClientDisconnect = pointer.Of(time.Minute)
	h, nodes, job := rvHarness(t, 1, job)
	a := mock.SystemAlloc()
	a.Job, a.JobID, a.Namespace, a.NodeID = job, job.ID, job.Namespace, nodes[0].ID
	a.DesiredStatus = structs.AllocDesiredStatusStop
	rvUnknownSince(time.Now().Add(-2 * time.Minute))(a)
	rvUpsert(t, h, a)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
		structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
	eval := &structs.Evaluation{
		ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: job.Type, JobID: job.ID,
		TriggeredBy: structs.EvalTriggerNodeUpdate, NodeID: nodes[0].ID, Status: structs.EvalStatusPending,
	}
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(t, h.Process(NewSystemScheduler, eval))
	stored, err := h.State.AllocByID(nil, a.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusLost, stored.ClientStatus)
}
