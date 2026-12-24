// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// newDoneRun is a batch job of 3 allocations of which the first one has done its work.
func newDoneRun(t *testing.T) *planRun {
	r := newPlanRun(t, 3, func(job *structs.Job) {
		job.Type, job.TaskGroups[0].Update, job.TaskGroups[0].Migrate = structs.JobTypeBatch, nil, nil
		job.TaskGroups[0].ReschedulePolicy = structs.DefaultBatchJobReschedulePolicy.Copy()
	})
	allocs, err := r.srv.State().AllocsByJob(nil, r.job.Namespace, r.job.ID, true)
	must.NoError(t, err)
	for _, a := range allocs {
		if a.Index() == 0 {
			up := a.Copy()
			up.ClientStatus = structs.AllocClientStatusComplete
			up.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: time.Now(), Events: []*structs.TaskEvent{
				structs.NewTaskEvent(structs.TaskStarted), structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(0)}}}
			must.NoError(t, r.srv.State().UpdateAllocsFromClient(structs.MsgTypeTestSetup, r.next(), []*structs.Allocation{up}))
		}
	}
	return r
}

// job plan shows how much of the work stays done in the new version and how much runs again.
func TestJobEndpoint_Plan_BatchWork(t *testing.T) {
	ci.Parallel(t)
	r := newDoneRun(t)
	for name, tc := range map[string]struct {
		change func(*structs.Job)
		rerun  bool
		want   structs.DesiredUpdates
	}{
		"nothing":     {func(*structs.Job) {}, false, structs.DesiredUpdates{Ignore: 3, Done: 1}},
		"in place":    {func(j *structs.Job) { j.Priority++ }, false, structs.DesiredUpdates{Ignore: 1, InPlaceUpdate: 2, Done: 1}},
		"count":       {func(j *structs.Job) { j.TaskGroups[0].Count = 4 }, false, structs.DesiredUpdates{Ignore: 1, InPlaceUpdate: 2, Place: 1, Done: 1}},
		"other tasks": {func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"a": "b"} }, false, structs.DesiredUpdates{Place: 1, DestructiveUpdate: 2, Rerun: 3}},
		"new run":     {func(*structs.Job) {}, true, structs.DesiredUpdates{Place: 1, InPlaceUpdate: 2, Rerun: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			job := r.job.Copy()
			tc.change(job)
			var resp structs.JobPlanResponse
			must.NoError(t, r.srv.RPC("Job.Plan", &structs.JobPlanRequest{Job: job, Diff: true, Rerun: tc.rerun, WriteRequest: r.write(job)}, &resp))
			got := *resp.Annotations.DesiredTGUpdates["web"]
			// What is done or stopped in an older version with other work is counted where it always was
			if name == "other tasks" || name == "new run" {
				got.Ignore = 0
			}
			must.Eq(t, tc.want, got)
			must.Len(t, 1, resp.Diff.TaskGroups)
			must.Eq(t, tc.want.Done, resp.Diff.TaskGroups[0].Updates[scheduler.UpdateTypeDone])
			must.Eq(t, tc.want.Rerun, resp.Diff.TaskGroups[0].Updates[scheduler.UpdateTypeRerun])
		})
	}
}

// Rerun makes a new version also when nothing changed, in which no work is done yet. Without
// it the same job makes none, and a changed one keeps what is done.
func TestJobEndpoint_Register_Rerun(t *testing.T) {
	ci.Parallel(t)
	r := newDoneRun(t)
	broker, err := r.srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{Topics: map[structs.Topic][]string{structs.TopicJob: {r.job.ID}},
		Namespace: r.job.Namespace, Index: 0})
	must.NoError(t, err)
	defer sub.Unsubscribe()
	register := func(rerun bool, change func(*structs.Job)) (version uint64, done int) {
		t.Helper()
		job := r.job.Copy()
		change(job)
		// A caller can not say what is done
		job.WorkVersions = map[string]uint64{"web": 0}
		var resp structs.JobRegisterResponse
		must.NoError(t, r.srv.RPC("Job.Register", &structs.JobRegisterRequest{Job: job, Rerun: rerun, WriteRequest: r.write(job)}, &resp))
		stored, err := r.srv.State().JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		eval, err := r.srv.State().EvalByID(nil, resp.EvalID)
		must.NoError(t, err)
		must.NotNil(t, eval)
		var summary structs.JobSummaryResponse
		must.NoError(t, r.srv.RPC("Job.Summary", &structs.JobSummaryRequest{JobID: job.ID,
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: job.Namespace}}, &summary))
		return stored.Version, summary.JobSummary.Work["web"].Done
	}
	same := func(*structs.Job) {}
	for i, tc := range []struct {
		rerun   bool
		change  func(*structs.Job)
		version uint64
		done    int
	}{
		{false, same, 0, 1},
		{false, func(j *structs.Job) { j.Priority++ }, 1, 1},
		{true, func(j *structs.Job) { j.Priority++ }, 2, 0},
		{false, func(j *structs.Job) { j.Priority++ }, 2, 0},
		{false, same, 3, 0},
	} {
		version, done := register(tc.rerun, tc.change)
		must.Eq(t, tc.version, version, must.Sprintf("registration %d", i))
		must.Eq(t, tc.done, done, must.Sprintf("registration %d", i))
	}

	// Each new version has its event
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for want := uint64(1); want <= 3; {
		events, err := sub.Next(ctx)
		must.NoError(t, err)
		for _, event := range events.Events {
			if event.Type != structs.TypeJobRegistered {
				continue
			}
			if version := event.Payload.(*structs.JobEvent).Job.Version; version > 0 {
				must.Eq(t, want, version)
				want++
			}
		}
	}
}

// Only a batch job that runs itself has work that is done.
func TestJobEndpoint_Rerun_Refused(t *testing.T) {
	ci.Parallel(t)
	r := newPlanRun(t, 0, func(*structs.Job) {})
	periodic, parameterized := mock.PeriodicJob(), mock.BatchJob()
	parameterized.ParameterizedJob = &structs.ParameterizedJobConfig{Payload: structs.DispatchPayloadOptional}
	for want, job := range map[string]*structs.Job{
		"not for a service job":                    mock.Job(),
		"not for a sysbatch job":                   mock.SystemBatchJob(),
		"not for a periodic or parameterized job":  periodic,
		"not for a periodic or parameterized job:": parameterized,
	} {
		tg, batch := job.TaskGroups[0], mock.BatchJob().TaskGroups[0]
		if tg.RestartPolicy == nil {
			tg.RestartPolicy, tg.ReschedulePolicy = batch.RestartPolicy, batch.ReschedulePolicy
		}
		err := r.srv.RPC("Job.Register", &structs.JobRegisterRequest{Job: job, Rerun: true, WriteRequest: r.write(job)}, &structs.JobRegisterResponse{})
		must.ErrorContains(t, err, want)
		err = r.srv.RPC("Job.Plan", &structs.JobPlanRequest{Job: job, Rerun: true, WriteRequest: r.write(job)}, &structs.JobPlanResponse{})
		must.ErrorContains(t, err, want)
		stored, err := r.srv.State().JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.Nil(t, stored)
	}
}
