// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// retryRun is a system job on a cluster in a bubble of synctest. Its evaluations are
// processed when they are due, as the broker does it.
type retryRun struct {
	*sr6Cluster
	job *structs.Job
}

func newRetryRun(t *testing.T, nodes int, jobType string) *retryRun {
	r := &retryRun{sr6Cluster: newSR6Cluster(t, nodes), job: sr6Job(jobType, "web")}
	r.OptimizePlan(true) // as the servers store it, with the time of the allocations
	r.register(r.job)
	r.trigger(structs.EvalTriggerJobRegister, "")
	r.report(r.job, structs.AllocClientStatusRunning)
	must.MapLen(t, nodes, r.live(r.job))
	return r
}

// trigger evaluates the job for something that happened, on a node or on none.
func (r *retryRun) trigger(by, nodeID string) {
	r.t.Helper()
	r.process(&structs.Evaluation{
		ID: uuid.Generate(), Namespace: r.job.Namespace, Priority: r.job.Priority, Type: r.job.Type, JobID: r.job.ID,
		TriggeredBy: by, NodeID: nodeID, Status: structs.EvalStatusPending, CreateTime: time.Now().UnixNano(),
	})
}

func (r *retryRun) process(eval *structs.Evaluation) {
	r.t.Helper()
	must.NoError(r.t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Evaluation{eval}))
	created, ended := len(r.CreateEvals), len(r.Evals)
	must.NoError(r.t, sr6Factory(r.job.Type)(testlog.HCLogger(r.t), nil, r.Snapshot(), r.Harness).Process(eval))
	stored := append([]*structs.Evaluation{}, r.CreateEvals[created:]...)
	for _, e := range r.Evals[ended:] {
		must.Eq(r.t, structs.EvalStatusComplete, e.Status)
		must.MapEmpty(r.t, e.FailedTGAllocs)
		stored = append(stored, e.Copy())
	}
	must.NoError(r.t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), stored))
}

// waiting returns the evaluations that wait for a time.
func (r *retryRun) waiting() (evals []*structs.Evaluation) {
	all, err := r.State.EvalsByJob(nil, r.job.Namespace, r.job.ID)
	must.NoError(r.t, err)
	for _, eval := range all {
		if eval.Status == structs.EvalStatusPending {
			must.False(r.t, eval.WaitUntil.IsZero())
			evals = append(evals, eval)
		}
	}
	return evals
}

func (r *retryRun) on(node int) []*structs.Allocation { return r.live(r.job)[r.nodes[node].ID] }

// fail lets the allocation on a node fail, as its client tells it, and evaluates the job.
func (r *retryRun) fail(node int) *structs.Allocation {
	r.t.Helper()
	must.Len(r.t, 1, r.on(node))
	alloc := r.on(node)[0]
	update := alloc.Copy()
	update.ClientStatus = structs.AllocClientStatusFailed
	update.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, Failed: true,
		StartedAt: time.Unix(0, alloc.CreateTime), FinishedAt: time.Now()}}
	must.NoError(r.t, r.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Allocation{update}))
	r.trigger(structs.EvalTriggerRetryFailedAlloc, "")
	return r.alloc(alloc.ID)
}

func (r *retryRun) alloc(id string) *structs.Allocation {
	alloc, err := r.State.AllocByID(nil, id)
	must.NoError(r.t, err)
	return alloc
}

// retry waits for the only evaluation that waits, processes it, and returns how long it was.
func (r *retryRun) retry() time.Duration {
	r.t.Helper()
	must.Len(r.t, 1, r.waiting())
	next := r.waiting()[0]
	wait := time.Until(next.WaitUntil)
	time.Sleep(wait)
	r.process(next)
	return wait
}

// A failed allocation of a system job is tried again on its node, each time after a longer
// wait, up to an hour. One that ran for more than an hour starts the waits again.
func TestSystemSched_RetriesFailedAlloc(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		r := newRetryRun(t, 2, structs.JobTypeSystem)
		other := r.on(1)[0].ID
		for i, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
			16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour} {
			time.Sleep(time.Second)
			failed := r.fail(0)
			must.SliceEmpty(t, r.on(0), must.Sprint("try ", i))
			must.Len(t, 1, r.waiting())
			must.Eq(t, r.waiting()[0].ID, failed.FollowupEvalID)
			must.Eq(t, structs.EvalTriggerRetryFailedAlloc, r.waiting()[0].TriggeredBy)
			must.Eq(t, 0, r.Evals[len(r.Evals)-1].QueuedAllocations["web"])

			must.Eq(t, want, r.retry(), must.Sprint("try ", i))
			must.Len(t, 1, r.on(0))
			must.Eq(t, failed.ID, r.on(0)[0].PreviousAllocation)
			events := r.on(0)[0].RescheduleTracker.Events
			must.LessEq(t, maxPastRescheduleEvents+1, len(events))
			must.Eq(t, want, events[len(events)-1].Delay)
			must.SliceEmpty(t, r.waiting())
		}
		time.Sleep(2 * time.Hour)
		r.fail(0)
		must.Eq(t, 30*time.Second, r.retry())
		must.Eq(t, other, r.on(1)[0].ID)
	})
}

// Whatever else evaluates the job does not shorten the wait, nor does it add an evaluation.
// Allocations that fail at about the same time share one.
func TestSystemSched_RetryWaits(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		r := newRetryRun(t, 3, structs.JobTypeSystem)
		r.fail(0)
		time.Sleep(10 * time.Second)
		r.trigger(structs.EvalTriggerNodeUpdate, r.nodes[2].ID)
		must.SliceEmpty(t, r.on(0))
		must.Len(t, 1, r.waiting())
		r.fail(1)
		must.Len(t, 2, r.waiting())
		must.SliceEmpty(t, r.on(0))
		time.Sleep(20 * time.Second)

		// The broker cancels the evaluation when a newer one of the job waits: that does it.
		r.trigger(structs.EvalTriggerNodeUpdate, r.nodes[2].ID)
		must.Len(t, 1, r.on(0))
		must.SliceEmpty(t, r.on(1))
	})
	synctest.Test(t, func(t *testing.T) {
		r := newRetryRun(t, 3, structs.JobTypeSystem)
		for i := range 2 { // two clients tell it before the job is evaluated
			update := r.on(i)[0].Copy()
			update.ClientStatus = structs.AllocClientStatusFailed
			update.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, Failed: true, FinishedAt: time.Now()}}
			must.NoError(t, r.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Allocation{update}))
			time.Sleep(time.Second)
		}
		r.trigger(structs.EvalTriggerRetryFailedAlloc, "")
		must.Eq(t, 29*time.Second, r.retry())
		must.MapLen(t, 3, r.live(r.job))
	})
}

// An evaluation that waited for a failed allocation and was cancelled gets a successor.
func TestSystemSched_RetryAfterCancelledEval(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		r := newRetryRun(t, 1, structs.JobTypeSystem)
		failed := r.fail(0)
		cancelled := r.waiting()[0].Copy()
		cancelled.Status = structs.EvalStatusCancelled
		must.NoError(t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Evaluation{cancelled}))
		time.Sleep(10 * time.Second)
		r.trigger(structs.EvalTriggerAllocStop, "")
		must.SliceEmpty(t, r.on(0))
		must.Len(t, 1, r.waiting())
		must.Eq(t, r.waiting()[0].ID, r.alloc(failed.ID).FollowupEvalID)
		must.Eq(t, 20*time.Second, r.retry())
		must.Len(t, 1, r.on(0))
	})
}

// What an operator does, a new version, and a change of the node itself do not wait.
func TestSystemSched_RetryAtOnce(t *testing.T) {
	ci.Parallel(t)
	for name, act := range map[string]func(r *retryRun){
		"job eval":    func(r *retryRun) { r.trigger(structs.EvalTriggerJobRegister, "") },
		"node update": func(r *retryRun) { r.trigger(structs.EvalTriggerNodeUpdate, r.nodes[0].ID) },
		"new version": func(r *retryRun) {
			r.job = sr6Change(r.job, func(job *structs.Job) { job.TaskGroups[0].Tasks[0].Env = map[string]string{"new": "1"} })
			r.register(r.job)
			r.trigger(structs.EvalTriggerNodeUpdate, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRetryRun(t, 1, structs.JobTypeSystem)
				r.fail(0)
				must.SliceEmpty(t, r.on(0))
				act(r)
				must.Len(t, 1, r.on(0))

				// The evaluation that still waits finds nothing to do.
				placed := r.on(0)[0].ID
				r.retry()
				must.Eq(t, placed, r.on(0)[0].ID)
			})
		})
	}
}

// Nothing waits for a node that takes no work, or for the end of a sysbatch job.
func TestSystemSched_NoRetry(t *testing.T) {
	ci.Parallel(t)
	t.Run("node takes no work", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRetryRun(t, 2, structs.JobTypeSystem)
			must.NoError(t, r.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, r.NextIndex(), r.nodes[0].ID,
				structs.NodeSchedulingIneligible, time.Now().Unix(), nil, false))
			r.fail(0)
			must.SliceEmpty(t, r.waiting())
			must.SliceEmpty(t, r.on(0))
		})
	})
	t.Run("sysbatch", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRetryRun(t, 2, structs.JobTypeSysBatch)
			alloc := r.on(0)[0].Copy()
			alloc.ClientStatus = structs.AllocClientStatusFailed
			must.NoError(t, r.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Allocation{alloc}))
			r.trigger(structs.EvalTriggerNodeUpdate, r.nodes[0].ID)
			must.SliceEmpty(t, r.waiting())
			must.SliceEmpty(t, r.on(0))
		})
	})
}
