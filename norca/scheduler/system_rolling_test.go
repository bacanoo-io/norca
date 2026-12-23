// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// rollingRun is a system job on a cluster in a bubble of synctest. Its evaluations are
// processed when they are due, as the broker does it.
type rollingRun struct {
	*sr6Cluster
	job *structs.Job
}

func newRollingRun(t *testing.T, nodes int, job *structs.Job) *rollingRun {
	r := &rollingRun{sr6Cluster: newSR6Cluster(t, nodes), job: job}
	r.OptimizePlan(true) // as the servers store it, with the time of a stop
	r.register(job)
	r.trigger(structs.EvalTriggerJobRegister)
	r.pass(time.Second)
	return r
}

// version registers the next version of the job.
func (r *rollingRun) version(change func(*structs.Job)) {
	r.job = sr6Change(r.job, change)
	r.register(r.job)
	r.trigger(structs.EvalTriggerJobRegister)
}

// trigger evaluates the job for something that happened.
func (r *rollingRun) trigger(by string) {
	eval := &structs.Evaluation{
		ID: uuid.Generate(), Namespace: r.job.Namespace, Priority: r.job.Priority, Type: r.job.Type, JobID: r.job.ID,
		TriggeredBy: by, Status: structs.EvalStatusPending, CreateTime: time.Now().UnixNano(),
	}
	must.NoError(r.t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Evaluation{eval}))
	r.processDue()
}

func (r *rollingRun) waiting() (evals []*structs.Evaluation) {
	all, err := r.State.EvalsByJob(nil, r.job.Namespace, r.job.ID)
	must.NoError(r.t, err)
	for _, eval := range all {
		if eval.Status == structs.EvalStatusPending {
			evals = append(evals, eval)
		}
	}
	return evals
}

func (r *rollingRun) processDue() {
	for _, eval := range r.waiting() {
		if time.Unix(0, eval.CreateTime).Add(eval.Wait).After(time.Now()) {
			continue
		}
		created, ended := len(r.CreateEvals), len(r.Evals)
		must.NoError(r.t, sr6Factory(r.job.Type)(testlog.HCLogger(r.t), nil, r.Snapshot(), r.Harness).Process(eval))
		stored := append(slices.Clone(r.Evals[ended:]), r.CreateEvals[created:]...)
		must.NoError(r.t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), stored))
	}
	r.report(r.job, structs.AllocClientStatusRunning)
}

// pass lets the time go on. At most one evaluation waits for the next round.
func (r *rollingRun) pass(d time.Duration) {
	for ; d > 0; d -= time.Second {
		time.Sleep(time.Second)
		r.processDue()
		must.LessEq(r.t, 1, len(r.waiting()), must.Sprint("evaluations of the next round"))
	}
}

// updated returns when an allocation of the group replaced an older version, or was stopped
// for one without a replacement, in seconds since the start.
func (r *rollingRun) updated(start time.Time, group string) (at []int) {
	allocs, err := r.State.AllocsByJob(nil, r.job.Namespace, r.job.ID, true)
	must.NoError(r.t, err)
	byID := map[string]*structs.Allocation{}
	for _, a := range allocs {
		byID[a.ID] = a
	}
	for _, a := range allocs {
		if a.TaskGroup != group {
			continue
		}
		if old := byID[a.PreviousAllocation]; old != nil && old.DesiredDescription == allocUpdating {
			at = append(at, int(time.Unix(0, a.CreateTime).Sub(start).Seconds()))
		}
	}
	slices.Sort(at)
	return at
}

func (r *rollingRun) versions() map[uint64]int {
	out := map[uint64]int{}
	for _, allocs := range r.live(r.job) {
		for _, a := range allocs {
			out[a.Job.Version]++
		}
	}
	return out
}

// "The job is updated at a rate of max_parallel, waiting stagger duration before the next set
// of updates": five nodes, two every 30 seconds, whatever happens in between.
func TestSystemSched_RollingUpdate(t *testing.T) {
	ci.Parallel(t)
	env := func(value string) func(*structs.Job) {
		return func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": value} }
	}
	for _, tc := range []struct {
		name    string
		during  func(r *rollingRun, second int)
		updated []int
		version uint64
	}{
		{"nothing else", func(*rollingRun, int) {}, []int{0, 0, 30, 30, 60}, 1},
		{"other evaluations each second", func(r *rollingRun, _ int) { r.trigger(structs.EvalTriggerNodeUpdate) },
			[]int{0, 0, 30, 30, 60}, 1},
		{"a new version during the update", func(r *rollingRun, second int) {
			if second == 10 {
				r.version(env("3"))
			}
		}, []int{0, 0, 30, 30, 60, 60, 90}, 2},
		{"the leader changes", func(r *rollingRun, second int) {
			if second == 20 { // the wait of the evaluation starts again
				for _, eval := range r.waiting() {
					eval = eval.Copy()
					eval.CreateTime = time.Now().UnixNano()
					must.NoError(r.t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Evaluation{eval}))
				}
			}
		}, []int{0, 0, 50, 50, 80}, 1},
		{"a shorter stagger during the update", func(r *rollingRun, second int) {
			if second == 5 {
				r.version(func(j *structs.Job) { env("3")(j); j.Update.Stagger = 10 * time.Second })
				for _, eval := range r.waiting() { // the one of the longer stagger comes for nothing
					if eval.Wait == 30*time.Second {
						eval = eval.Copy()
						eval.Status = structs.EvalStatusCancelled
						must.NoError(r.t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Evaluation{eval}))
					}
				}
			}
		}, []int{0, 0, 10, 10, 20, 20, 30}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				job := sr6Job(structs.JobTypeSystem, "web")
				job.Update = structs.UpdateStrategy{MaxParallel: 2, Stagger: 30 * time.Second}
				r := newRollingRun(t, 5, job)
				start := time.Now()
				r.version(env("2"))
				for second := range 120 {
					tc.during(r, second)
					r.pass(time.Second)
				}
				must.Eq(t, tc.updated, r.updated(start, "web"))
				must.Eq(t, map[uint64]int{tc.version: 5}, r.versions())
				must.SliceEmpty(t, r.waiting(), must.Sprint("the update is over"))
			})
		})
	}
}

// A node is down while the job is updated. It is no part of the rounds. When it is back it
// gets the new version, and that takes a place of the round.
func TestSystemSched_RollingUpdateNodeDown(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		job := sr6Job(structs.JobTypeSystem, "web")
		job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
		r := newRollingRun(t, 4, job)
		status := func(status string) {
			must.NoError(t, r.State.UpdateNodeStatus(structs.MsgTypeTestSetup, r.NextIndex(), r.nodes[0].ID, status, 0, nil))
			r.trigger(structs.EvalTriggerNodeUpdate)
		}
		status(structs.NodeStatusDown)
		start := time.Now()
		r.version(func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"} })
		r.pass(40 * time.Second)
		status(structs.NodeStatusReady)
		must.Eq(t, map[uint64]int{0: 1, 1: 3}, r.versions(), must.Sprint("it does not wait"))
		r.pass(100 * time.Second)
		must.Eq(t, []int{0, 30, 70}, r.updated(start, "web"))
		must.Eq(t, map[uint64]int{1: 4}, r.versions())
		must.SliceEmpty(t, r.waiting())
	})
}

// The constraint of a new version leaves out all nodes, which is likely a mistake. The
// allocations are stopped at the rate of the update, and not all at once.
func TestSystemSched_RollingUpdateLeavesNodesOut(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		job := sr6Job(structs.JobTypeSystem, "web")
		job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
		r := newRollingRun(t, 4, job)
		r.version(func(j *structs.Job) {
			j.Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: "none", Operand: "="}}
		})
		for _, left := range []int{3, 2, 1, 0} {
			r.trigger(structs.EvalTriggerNodeUpdate)
			r.pass(15 * time.Second)
			r.trigger(structs.EvalTriggerNodeUpdate)
			must.MapLen(t, left, r.live(r.job))
			r.pass(15 * time.Second)
		}
		must.SliceEmpty(t, r.waiting())
	})
}

// The clock of the server that evaluates differs from that of the leader, which sets the
// times of the allocations, or was set back. That moves a round by less than stagger.
func TestUpdateLimits_Clock(t *testing.T) {
	ci.Parallel(t)
	job := sr6Job(structs.JobTypeSystem, "web")
	job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
	now := time.Now()
	for _, tc := range []struct {
		created time.Duration // before now
		wait    time.Duration // 0 when the place is free
	}{
		{0, 30 * time.Second}, {10 * time.Second, 20 * time.Second}, {30 * time.Second, 0}, {time.Hour, 0},
		{-10 * time.Second, 40 * time.Second}, {-time.Hour, 0},
	} {
		replaced := &structs.Allocation{ID: "new", TaskGroup: "web", Job: job, PreviousAllocation: "collected",
			CreateTime: now.Add(-tc.created).UnixNano()}
		limits := newUpdateLimits(job, []*structs.Allocation{replaced}, now)
		if tc.wait == 0 {
			must.True(t, limits.take("web"))
			must.False(t, limits.take("web"))
			limits.giveBack("web")
			must.True(t, limits.take("web"))
			continue
		}
		must.False(t, limits.take("web"))
		must.Eq(t, tc.wait, limits.wait([]allocTuple{{TaskGroup: &structs.TaskGroup{Name: "web"}}}))
	}
}

// No plan of the evaluation comes through, and it runs out of tries. The updates that
// max_parallel holds back do not end with it: the next round is made.
func TestSystemSched_RollingUpdateOutOfTries(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 3)
	job := sr6Job(structs.JobTypeSystem, "web")
	job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"} })
	c.register(next)
	c.Planner = &RejectPlan{c.Harness}
	_, eval := c.evaluate(next, structs.EvalTriggerJobRegister, false)
	must.Eq(t, structs.EvalStatusFailed, eval.Status)
	must.Len(t, 1, c.CreateEvals)
	must.Eq(t, structs.EvalTriggerRollingUpdate, c.CreateEvals[0].TriggeredBy)
	must.Eq(t, c.CreateEvals[0].ID, eval.NextEval)
}

// A sysbatch job ran on nodes that its new version leaves out. What it left there is no
// update that waits for a round, so the update comes to its end.
func TestSysBatch_RollingUpdateLeavesNodesOut(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		job := sr6Job(structs.JobTypeSysBatch, "web")
		job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
		r := newRollingRun(t, 3, job)
		node := r.nodes[0].Copy()
		node.Meta["zone"] = "one"
		must.NoError(t, node.ComputeClass())
		must.NoError(t, r.State.UpsertNode(structs.MsgTypeTestSetup, r.NextIndex(), node))
		r.version(func(j *structs.Job) {
			j.Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: "one", Operand: "="}}
			j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"}
		})
		r.pass(3 * time.Minute)
		must.Eq(t, map[uint64]int{1: 1}, r.versions())
		must.SliceEmpty(t, r.waiting())
		r.trigger(structs.EvalTriggerNodeUpdate)
		must.SliceEmpty(t, r.waiting(), must.Sprint("the update goes on"))
	})
}

// `norca job plan` tells when the next round comes, also while an evaluation waits for it.
func TestSystemSched_RollingUpdatePlan(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 3)
	job := sr6Job(structs.JobTypeSystem, "web")
	job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"} })
	c.register(next)
	c.evaluate(next, structs.EvalTriggerJobRegister, false)
	must.Len(t, 1, c.CreateEvals)
	c.evaluate(next, structs.EvalTriggerJobRegister, true)
	must.Len(t, 2, c.CreateEvals)
	must.Eq(t, structs.EvalTriggerRollingUpdate, c.CreateEvals[1].TriggeredBy)
	must.LessEq(t, 30*time.Second, c.CreateEvals[1].Wait)
}
