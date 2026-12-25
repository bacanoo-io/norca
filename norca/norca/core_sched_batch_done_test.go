// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"math"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// All work of a batch job is done, that of one allocation just before a drain stopped
// it. The garbage collection leaves the allocations while the job is there, so that a
// later evaluation starts nothing, also when the count went up and down in between.
func TestCoreScheduler_EvalGC_BatchWorkDone(t *testing.T) {
	ci.Parallel(t)
	for _, scaled := range []bool{false, true} {
		h := scheduler.NewHarness(t)
		h.OptimizePlan(true)
		nodes := []*structs.Node{mock.Node(), mock.Node()}
		for _, n := range nodes {
			must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		}
		job := mock.BatchJob()
		job.TaskGroups[0].Count, job.TaskGroups[0].Networks = 2, nil
		must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

		eval := func() {
			e := &structs.Evaluation{Namespace: job.Namespace, ID: uuid.Generate(), Priority: job.Priority, Type: job.Type,
				TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID, Status: structs.EvalStatusPending}
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{e}))
			must.NoError(t, h.Process(scheduler.NewBatchScheduler, e))
			done := h.Evals[len(h.Evals)-1].Copy()
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{done}))
		}
		allocs := func() []*structs.Allocation {
			out, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
			must.NoError(t, err)
			return out
		}
		finish := func() {
			for _, a := range allocs() {
				if a.ClientTerminalStatus() {
					continue
				}
				up := a.Copy()
				up.ClientStatus = structs.AllocClientStatusComplete
				up.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: time.Now(), Events: []*structs.TaskEvent{
					structs.NewTaskEvent(structs.TaskStarted), structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(0)}}}
				must.NoError(t, h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{up}))
			}
		}
		scale := func(count int) {
			_, err := h.State.ScaleJob(structs.MsgTypeTestSetup, h.NextIndex(), job.Namespace, job.ID, "web", count, time.Now().UnixNano())
			must.NoError(t, err)
			eval()
		}

		eval()
		must.Len(t, 2, allocs())
		for _, n := range nodes {
			must.NoError(t, h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, h.NextIndex(), n.ID, structs.NodeSchedulingIneligible, time.Now().Unix(), nil, false))
		}
		must.NoError(t, h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, h.NextIndex(),
			map[string]*structs.DesiredTransition{allocs()[0].ID: {Migrate: pointer.Of(true)}}, nil))
		eval()
		finish()
		for _, n := range nodes {
			must.NoError(t, h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, h.NextIndex(), n.ID, structs.NodeSchedulingEligible, time.Now().Unix(), nil, false))
		}
		want := 2
		if scaled {
			scale(3)
			finish()
			want = 3
			scale(2)
		}
		must.Len(t, want, allocs())

		snap, err := h.State.Snapshot()
		must.NoError(t, err)
		core := &CoreScheduler{snap: snap, logger: testlog.HCLogger(t)}
		evals, err := h.State.EvalsByJob(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.SliceNotEmpty(t, evals)
		for _, e := range evals {
			_, collected, err := core.gcEval(e, math.MaxUint64, false)
			must.NoError(t, err)
			must.SliceEmpty(t, collected, must.Sprintf("scaled: %v", scaled))
		}
		eval()
		eval()
		must.Len(t, want, allocs())
	}
}

// The work that an older version of the job has done keeps its allocations too, as long as the
// tasks are the same. Those of a version with other tasks go.
func TestCoreScheduler_EvalGC_BatchWorkOfOlderVersion(t *testing.T) {
	ci.Parallel(t)
	h := scheduler.NewHarness(t)
	job := mock.BatchJob()
	upsert := func(change func(*structs.Job)) {
		next := job.Copy()
		change(next)
		must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
		job = next
	}
	upsert(func(*structs.Job) {})
	eval := mock.Eval()
	eval.JobID, eval.Type, eval.Status = job.ID, job.Type, structs.EvalStatusComplete
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	alloc := mock.BatchAlloc()
	alloc.Job, alloc.JobID, alloc.EvalID = job, job.ID, eval.ID
	alloc.ClientStatus = structs.AllocClientStatusComplete
	alloc.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: time.Now(), Events: []*structs.TaskEvent{
		structs.NewTaskEvent(structs.TaskStarted), structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(0)}}}
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{alloc}))

	collected := func() (bool, []string) {
		snap, err := h.State.Snapshot()
		must.NoError(t, err)
		gc, ids, err := (&CoreScheduler{snap: snap, logger: testlog.HCLogger(t)}).gcEval(eval, math.MaxUint64, false)
		must.NoError(t, err)
		return gc, ids
	}
	upsert(func(j *structs.Job) { j.Priority++ })
	gc, ids := collected()
	must.False(t, gc)
	must.SliceEmpty(t, ids)

	upsert(func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"new": "yes"} })
	gc, ids = collected()
	must.True(t, gc)
	must.Eq(t, []string{alloc.ID}, ids)
}

// What a batch job has done, and what was interrupted or failed and is not to be done again, is known as
// long as the job is there: no garbage collection takes it from a stopped job that stays, so
// that `norca job run` goes on with the rest. It goes when the job goes.
func TestCoreScheduler_GC_StoppedBatchJobRemembers(t *testing.T) {
	ci.Parallel(t)
	srv, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	store, index := srv.fsm.State(), uint64(1000)
	next := func() uint64 { index++; return index }

	job := mock.BatchJob()
	job.TaskGroups[0].Count = 5
	job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: structs.RescheduleInterruptedFail}
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))
	alloc := func(at uint, desired, client string, exit int, killed bool) *structs.Allocation {
		eval := mock.Eval()
		eval.JobID, eval.Type, eval.Status = job.ID, job.Type, structs.EvalStatusComplete
		must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, next(), []*structs.Evaluation{eval}))
		a := mock.BatchAlloc()
		a.Job, a.JobID, a.EvalID, a.Name = job, job.ID, eval.ID, structs.AllocName(job.ID, "web", at)
		a.DesiredStatus, a.ClientStatus = desired, client
		events := []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskStarted), structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(exit)}
		if killed {
			events = append(events, structs.NewTaskEvent(structs.TaskKilled))
		}
		a.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, Failed: exit != 0 && !killed,
			StartedAt: time.Now(), FinishedAt: time.Now(), Events: events}}
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), []*structs.Allocation{a}))
		return a
	}
	done := alloc(0, structs.AllocDesiredStatusRun, structs.AllocClientStatusComplete, 0, false)
	interrupted := alloc(1, structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete, 143, true)
	earlier := alloc(2, structs.AllocDesiredStatusStop, structs.AllocClientStatusFailed, 1, false)
	failed := alloc(2, structs.AllocDesiredStatusRun, structs.AllocClientStatusFailed, 1, false)
	// Its client has not ended it yet: the job cannot go
	ending := alloc(3, structs.AllocDesiredStatusStop, structs.AllocClientStatusRunning, 0, false)

	stopped := job.Copy()
	stopped.Stop = true
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, stopped))
	stored, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, structs.JobStatusDead, stored.Status)

	collect := func(kind string) (left []string) {
		snap, err := store.Snapshot()
		must.NoError(t, err)
		must.NoError(t, NewCoreScheduler(srv, snap).Process(srv.coreJobEval(kind, next())))
		allocs, err := store.AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		for _, a := range allocs {
			left = append(left, a.ID)
		}
		return left
	}
	must.SliceContainsAll(t, []string{done.ID, interrupted.ID, failed.ID, ending.ID}, collect(structs.CoreJobForceGC))
	must.SliceNotContains(t, collect(structs.CoreJobEvalGC), earlier.ID)

	started := job.Copy()
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, started))
	allocs, err := store.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	must.Eq(t, structs.TaskGroupWork{Desired: 5, Done: 1, Interrupted: 2, Failed: 1}, structs.BatchWork(started, allocs)["web"])

	stopped = stopped.Copy()
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, stopped))
	ended := ending.Copy()
	ended.ClientStatus = structs.AllocClientStatusComplete
	must.NoError(t, store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, next(), []*structs.Allocation{ended}))
	must.SliceEmpty(t, collect(structs.CoreJobForceGC))
	gone, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Nil(t, gone)
}
