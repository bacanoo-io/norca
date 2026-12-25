// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
)

// settleAlloc returns an allocation of a batch job with two instances whose task ended with
// exit code 0, by itself or killed, or runs.
func settleAlloc(id string, index uint, created uint64, desired, client string, killed bool) *Allocation {
	job := &Job{ID: "job", Version: 1, Type: JobTypeBatch, TaskGroups: []*TaskGroup{{Name: "web", Count: 2, Tasks: []*Task{{Name: "web"}}}}}
	a := &Allocation{
		ID: id, Name: AllocName("job", "web", index), JobID: "job", TaskGroup: "web", Job: job, CreateIndex: created,
		DesiredStatus: desired, ClientStatus: client,
		TaskStates: map[string]*TaskState{"web": {State: TaskStateRunning}},
	}
	if client == AllocClientStatusComplete {
		events := []*TaskEvent{NewTaskEvent(TaskTerminated)}
		if killed {
			events = append(events, NewTaskEvent(TaskKilled))
		}
		a.TaskStates["web"] = &TaskState{State: TaskStateDead, Events: events}
	}
	return a
}

func TestSettleBatch(t *testing.T) {
	ci.Parallel(t)
	const (
		run, stop, evict        = AllocDesiredStatusRun, AllocDesiredStatusStop, AllocDesiredStatusEvict
		complete, running, lost = AllocClientStatusComplete, AllocClientStatusRunning, AllocClientStatusLost
	)
	older := func(a *Allocation) *Allocation {
		a.Job = a.Job.Copy()
		a.Job.Version = 0
		return a
	}
	for name, tc := range map[string]struct {
		allocs       []*Allocation
		done, double []string
	}{
		"nothing": {},
		"nothing is done": {allocs: []*Allocation{
			settleAlloc("a", 0, 1, run, running, false), settleAlloc("b", 1, 1, stop, complete, true)}},
		"done": {allocs: []*Allocation{
			settleAlloc("a", 0, 1, run, complete, false), settleAlloc("b", 1, 1, run, running, false)}, done: []string{"a"}},
		"done while it was preempted": {allocs: []*Allocation{
			settleAlloc("a", 0, 1, evict, complete, false), settleAlloc("b", 0, 2, run, running, false), settleAlloc("c", 1, 1, run, running, false),
		}, done: []string{"a"}, double: []string{"b"}},
		"the later one did it": {allocs: []*Allocation{
			settleAlloc("a", 0, 1, stop, complete, true), settleAlloc("b", 0, 2, run, complete, false)}, done: []string{"b"}, double: []string{"a"}},
		"done twice": {allocs: []*Allocation{
			settleAlloc("b", 0, 2, run, complete, false), settleAlloc("a", 0, 1, stop, complete, false)}, done: []string{"a"}, double: []string{"b"}},
		"done twice, placed at once": {allocs: []*Allocation{
			settleAlloc("b", 0, 1, run, complete, false), settleAlloc("a", 0, 1, stop, complete, false)}, done: []string{"a"}, double: []string{"b"}},
		"done in an older version": {allocs: []*Allocation{
			older(settleAlloc("a", 0, 1, run, complete, false)), settleAlloc("b", 0, 2, run, running, false)}},
		"done in both versions": {allocs: []*Allocation{
			older(settleAlloc("a", 0, 1, run, complete, false)), settleAlloc("b", 0, 2, run, complete, false),
		}, done: []string{"b"}, double: []string{"a"}},
		"a lost one tells nothing": {allocs: []*Allocation{settleAlloc("a", 0, 1, stop, lost, false)}},
	} {
		t.Run(name, func(t *testing.T) {
			allocs := map[string]*Allocation{}
			for _, a := range tc.allocs {
				allocs[a.ID] = a
			}
			job := settleAlloc("", 0, 0, "", "", false).Job
			work := SettleBatch(job, allocs)
			must.Eq(t, tc.done, slices.Sorted(maps.Keys(work.Done)))
			must.Eq(t, tc.double, slices.Sorted(maps.Keys(work.Double)))
			must.MapEmpty(t, work.Interrupted)

			// What is done stays so when interrupted work is not done again
			job.TaskGroups[0].ReschedulePolicy = &ReschedulePolicy{Interrupted: RescheduleInterruptedFail}
			must.Eq(t, tc.done, slices.Sorted(maps.Keys(SettleBatch(job, allocs).Done)))
		})
	}
}

// Work that was started and stopped before its end is not done again with
// interrupted = "fail". The newest allocation of the name tells it.
func TestSettleBatch_Interrupted(t *testing.T) {
	ci.Parallel(t)
	const (
		run, stop, evict = AllocDesiredStatusRun, AllocDesiredStatusStop, AllocDesiredStatusEvict
		complete         = AllocClientStatusComplete
		running          = AllocClientStatusRunning
	)
	change := func(a *Allocation, do func(*Allocation)) *Allocation { do(a); return a }
	started := func(a *Allocation) {
		for _, state := range a.TaskStates {
			state.StartedAt = time.Now()
		}
	}
	killed := func(id string, created uint64, desired string) *Allocation {
		return change(settleAlloc(id, 0, created, desired, complete, true), started)
	}
	failed := func(a *Allocation) { started(a); failByItself(a) }
	tooOften := func(a *Allocation) {
		a.RescheduleTracker = &RescheduleTracker{Events: []*RescheduleEvent{{RescheduleTime: time.Now().UnixNano()}}}
	}
	older := func(a *Allocation) { a.Job = a.Job.Copy(); a.Job.Version = 0 }

	for name, tc := range map[string]struct {
		allocs              []*Allocation
		interrupted, double []string
		failed              []string
	}{
		"drained":                        {allocs: []*Allocation{killed("a", 1, stop)}, interrupted: []string{"a"}},
		"preempted":                      {allocs: []*Allocation{killed("a", 1, evict)}, interrupted: []string{"a"}},
		"stopped by its client":          {allocs: []*Allocation{killed("a", 1, run)}, interrupted: []string{"a"}},
		"lost":                           {allocs: []*Allocation{settleAlloc("a", 0, 1, stop, AllocClientStatusLost, false)}, interrupted: []string{"a"}},
		"stopped, still runs":            {allocs: []*Allocation{settleAlloc("a", 0, 1, stop, running, false)}, interrupted: []string{"a"}},
		"stopped, nobody knows":          {allocs: []*Allocation{settleAlloc("a", 0, 1, stop, AllocClientStatusPending, false)}, interrupted: []string{"a"}},
		"stopped, client is away":        {allocs: []*Allocation{settleAlloc("a", 0, 1, stop, AllocClientStatusUnknown, false)}, interrupted: []string{"a"}},
		"client is away":                 {allocs: []*Allocation{settleAlloc("a", 0, 1, run, AllocClientStatusUnknown, false)}},
		"never started":                  {allocs: []*Allocation{settleAlloc("a", 0, 1, stop, complete, true)}},
		"an operator asked for it":       {allocs: []*Allocation{change(killed("a", 1, stop), func(a *Allocation) { a.DesiredTransition.ForceReschedule = pointer.Of(true) })}},
		"failed":                         {allocs: []*Allocation{change(killed("a", 1, run), failed)}},
		"failed, then stopped":           {allocs: []*Allocation{change(killed("a", 1, stop), failed)}},
		"failed, then replaced":          {allocs: []*Allocation{change(killed("a", 1, stop), failed), killed("b", 2, stop)}, interrupted: []string{"b"}, double: []string{"a"}},
		"failed too often, then stopped": {allocs: []*Allocation{change(change(killed("a", 1, stop), failed), tooOften)}, failed: []string{"a"}},
		"failed too often":               {allocs: []*Allocation{change(change(killed("a", 1, run), failed), tooOften)}, failed: []string{"a"}},
		"failed too often, asked for": {allocs: []*Allocation{change(killed("a", 1, run), func(a *Allocation) {
			failed(a)
			tooOften(a)
			a.DesiredTransition.ForceReschedule = pointer.Of(true)
		})}},
		"failed too often, older": {allocs: []*Allocation{change(change(change(killed("a", 1, run), failed), tooOften), older)}},
		"failed too often, not told how": {allocs: []*Allocation{change(killed("a", 1, run), func(a *Allocation) {
			a.ClientStatus, a.TaskStates = AllocClientStatusFailed, nil
			tooOften(a)
		})}, failed: []string{"a"}},
		"interrupted, the next failed too often": {allocs: []*Allocation{killed("a", 1, stop), change(change(killed("b", 2, run), failed), tooOften)},
			failed: []string{"b"}, double: []string{"a"}},
		"failed, nobody knows how, stopped": {allocs: []*Allocation{change(killed("a", 1, stop), func(a *Allocation) {
			a.ClientStatus, a.TaskStates = AllocClientStatusFailed, map[string]*TaskState{"web": {FinishedAt: time.Now()}}
		})}, interrupted: []string{"a"}},
		"older version":       {allocs: []*Allocation{change(killed("a", 1, stop), older)}},
		"another one runs":    {allocs: []*Allocation{killed("a", 1, stop), settleAlloc("b", 0, 2, run, running, false)}},
		"an older one runs":   {allocs: []*Allocation{settleAlloc("a", 0, 1, run, running, false), killed("b", 2, stop)}},
		"the next one failed": {allocs: []*Allocation{killed("a", 1, stop), change(killed("b", 2, run), failed)}},
		"both interrupted":    {allocs: []*Allocation{killed("a", 1, stop), killed("b", 2, evict)}, interrupted: []string{"b"}, double: []string{"a"}},
	} {
		t.Run(name, func(t *testing.T) {
			job := settleAlloc("", 0, 0, "", "", false).Job
			job.TaskGroups[0].ReschedulePolicy = &ReschedulePolicy{Attempts: 1, Interval: time.Hour, Interrupted: RescheduleInterruptedFail}
			allocs := map[string]*Allocation{}
			for _, a := range tc.allocs {
				allocs[a.ID] = a
			}
			work := SettleBatch(job, allocs)
			must.MapEmpty(t, work.Done)
			must.Eq(t, tc.interrupted, slices.Sorted(maps.Keys(work.Interrupted)))
			must.Eq(t, tc.failed, slices.Sorted(maps.Keys(work.Failed)))
			must.Eq(t, tc.double, slices.Sorted(maps.Keys(work.Double)))

			job.TaskGroups[0].ReschedulePolicy.Interrupted = RescheduleInterruptedRerun
			work = SettleBatch(job, allocs)
			must.MapEmpty(t, work.Interrupted)
			must.MapEmpty(t, work.Failed)
		})
	}
}

func failByItself(a *Allocation) {
	a.ClientStatus = AllocClientStatusFailed
	for _, state := range a.TaskStates {
		state.State, state.Failed, state.FinishedAt = TaskStateDead, true, time.Now()
	}
}

// The work goes on in a newer version of the job. Which allocation had the place of the name
// last tells what became of it, and the reschedule block of the new version tells whether one
// that failed has an attempt left.
func TestSettleBatch_InterruptedInNewVersion(t *testing.T) {
	ci.Parallel(t)
	const run, stop = AllocDesiredStatusRun, AllocDesiredStatusStop
	alloc := func(id string, created, version uint64, desired string, failed bool) *Allocation {
		a := settleAlloc(id, 0, created, desired, AllocClientStatusComplete, true)
		a.Job.Version = version
		a.TaskStates["web"].StartedAt = time.Now()
		if failed {
			failByItself(a)
		}
		return a
	}
	for name, tc := range map[string]struct {
		allocs              []*Allocation
		interrupted, failed []string
		attempts            int
	}{
		"interrupted":                            {allocs: []*Allocation{alloc("a", 1, 1, stop, false)}, interrupted: []string{"a"}},
		"failed for good, then stopped":          {allocs: []*Allocation{alloc("a", 1, 1, stop, true)}, failed: []string{"a"}},
		"failed for good":                        {allocs: []*Allocation{alloc("a", 1, 1, run, true)}, failed: []string{"a"}},
		"failed, more attempts now":              {allocs: []*Allocation{alloc("a", 1, 1, run, true)}, attempts: 1},
		"the first one went on and failed":       {allocs: []*Allocation{alloc("a", 1, 2, run, true), alloc("b", 2, 1, stop, false)}, failed: []string{"a"}},
		"the first one failed before the change": {allocs: []*Allocation{alloc("a", 1, 1, run, true), alloc("b", 2, 1, stop, false)}, failed: []string{"a"}},
		"placed for one that had failed":         {allocs: []*Allocation{alloc("a", 1, 1, run, true), alloc("b", 2, 2, stop, false)}, interrupted: []string{"b"}},
	} {
		t.Run(name, func(t *testing.T) {
			job := settleAlloc("", 0, 0, "", "", false).Job
			job.Version, job.WorkVersions = 2, map[string]uint64{"web": 1}
			job.TaskGroups[0].ReschedulePolicy = &ReschedulePolicy{Attempts: tc.attempts, Interval: time.Hour, Interrupted: RescheduleInterruptedFail}
			allocs := map[string]*Allocation{}
			for _, a := range tc.allocs {
				allocs[a.ID] = a
			}
			work := SettleBatch(job, allocs)
			must.Eq(t, tc.interrupted, slices.Sorted(maps.Keys(work.Interrupted)))
			must.Eq(t, tc.failed, slices.Sorted(maps.Keys(work.Failed)))
		})
	}
}

// Each piece of work counts once, and what is above the count does not.
func TestBatchWork(t *testing.T) {
	ci.Parallel(t)
	const run, stop, complete = AllocDesiredStatusRun, AllocDesiredStatusStop, AllocClientStatusComplete
	allocs := []*Allocation{
		settleAlloc("a", 0, 1, run, complete, false), settleAlloc("again", 0, 2, run, complete, false),
		settleAlloc("b", 1, 1, stop, AllocClientStatusLost, false), settleAlloc("c", 2, 1, run, complete, true),
		settleAlloc("above", 3, 1, run, complete, false),
	}
	failByItself(allocs[3])
	job := allocs[0].Job
	job.TaskGroups[0].Count, job.TaskGroups[0].ReschedulePolicy = 3, &ReschedulePolicy{}
	must.Eq(t, map[string]TaskGroupWork{"web": {Desired: 3, Done: 1}}, BatchWork(job, allocs))
	job.TaskGroups[0].ReschedulePolicy = &ReschedulePolicy{Interrupted: RescheduleInterruptedFail}
	must.Eq(t, map[string]TaskGroupWork{"web": {Desired: 3, Done: 1, Interrupted: 1, Failed: 1}}, BatchWork(job, allocs))
	must.Eq(t, map[string]TaskGroupWork{"web": {Desired: 3}}, BatchWork(job, nil))

	for _, change := range []func(*Job){
		func(j *Job) { j.Type = JobTypeService }, func(j *Job) { j.Type = JobTypeSysBatch },
		func(j *Job) { j.Periodic = &PeriodicConfig{} }, func(j *Job) { j.ParameterizedJob = &ParameterizedJobConfig{} },
	} {
		other := job.Copy()
		change(other)
		must.MapEmpty(t, BatchWork(other, allocs))
	}
	must.MapEmpty(t, BatchWork(nil, allocs))
}

// The client tells that it had never started what the servers stopped: the work is to be
// done, and nothing was placed for it before.
func TestAllocation_EndNeedsEval_NeverStarted(t *testing.T) {
	ci.Parallel(t)
	stopped := settleAlloc("a", 0, 1, AllocDesiredStatusStop, AllocClientStatusPending, false)
	end := settleAlloc("a", 0, 1, AllocDesiredStatusStop, AllocClientStatusComplete, true)
	job := stopped.Job.Copy()
	must.False(t, stopped.EndNeedsEval(end, job))
	job.TaskGroups[0].ReschedulePolicy = &ReschedulePolicy{Interrupted: RescheduleInterruptedFail}
	must.True(t, stopped.EndNeedsEval(end, job))
	must.False(t, end.EndNeedsEval(end, job), must.Sprint("it was told before"))

	end.TaskStates["web"].StartedAt = time.Now()
	must.False(t, stopped.EndNeedsEval(end, job))
}

// Whether a task was started decides whether work can be placed again without doing a part of
// it twice. What runs after the main tasks does no work of its own.
func TestAllocation_MayHaveStarted(t *testing.T) {
	ci.Parallel(t)
	never := &TaskState{State: TaskStateDead, FinishedAt: time.Now(), Events: []*TaskEvent{NewTaskEvent(TaskReceived), NewTaskEvent(TaskKilled)}}
	ran := &TaskState{State: TaskStateDead, StartedAt: time.Now(), FinishedAt: time.Now(), Events: []*TaskEvent{NewTaskEvent(TaskStarted)}}
	const complete, failed = AllocClientStatusComplete, AllocClientStatusFailed
	for name, tc := range map[string]struct {
		client string
		states map[string]*TaskState
		noJob  bool
		want   bool
	}{
		"never":                {client: complete, states: map[string]*TaskState{"web": never, "pre": never, "post": never}},
		"no state":             {client: complete},
		"ran":                  {client: complete, states: map[string]*TaskState{"web": ran, "pre": ran, "post": ran}, want: true},
		"only poststop":        {client: complete, states: map[string]*TaskState{"web": never, "pre": never, "post": ran}},
		"only prestart":        {client: complete, states: map[string]*TaskState{"web": never, "pre": ran, "post": never}, want: true},
		"poststop, no job":     {client: complete, states: map[string]*TaskState{"web": never, "post": ran}, noJob: true, want: true},
		"failed, never":        {client: failed, states: map[string]*TaskState{"web": never, "pre": never, "post": never}},
		"failed, poststop":     {client: failed, states: map[string]*TaskState{"web": never, "pre": never, "post": ran}},
		"failed, nobody knows": {client: failed, states: map[string]*TaskState{"web": {FinishedAt: time.Now()}, "pre": {FinishedAt: time.Now()}, "post": {FinishedAt: time.Now()}}, want: true},
		"failed, no state":     {client: failed, want: true},
		"still running":        {client: AllocClientStatusRunning, states: map[string]*TaskState{"web": never}, want: true},
		"lost":                 {client: AllocClientStatusLost, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			a := settleAlloc("a", 0, 1, AllocDesiredStatusStop, tc.client, true)
			a.Job.TaskGroups[0].Tasks = append(a.Job.TaskGroups[0].Tasks,
				&Task{Name: "pre", Lifecycle: &TaskLifecycleConfig{Hook: TaskLifecycleHookPrestart}},
				&Task{Name: "post", Lifecycle: &TaskLifecycleConfig{Hook: TaskLifecycleHookPoststop}})
			a.TaskStates = tc.states
			if tc.noJob {
				a.Job = nil
			}
			must.Eq(t, tc.want, a.MayHaveStarted())
		})
	}
}

func TestReschedulePolicy_Interrupted(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct{ jobType, value, err, warning string }{
		{jobType: JobTypeBatch, value: ""},
		{jobType: JobTypeBatch, value: "rerun"},
		{jobType: JobTypeBatch, value: "fail"},
		{jobType: JobTypeBatch, value: "no", err: `invalid value "no" for interrupted`},
		{jobType: JobTypeSysBatch, value: "fail", warning: "interrupted of the reschedule block has no effect in a sysbatch job"},
		{jobType: JobTypeSysBatch, value: "no", err: `invalid value "no" for interrupted`, warning: "has no effect in a sysbatch job"},
		{jobType: JobTypeService, value: "fail", err: "can only be set in batch jobs, not in a service job"},
	} {
		t.Run(tc.jobType+" "+tc.value, func(t *testing.T) {
			job := testJob()
			job.Type = tc.jobType
			policy := DefaultBatchJobReschedulePolicy
			policy.Interrupted = tc.value
			group := job.TaskGroups[0]
			group.ReschedulePolicy = &policy
			text := func(err error) string {
				if err == nil {
					return ""
				}
				return err.Error()
			}
			err, warning := text(group.Validate(job)), text(group.Warnings(job))
			must.Eq(t, tc.err != "", strings.Contains(err, "interrupted"), must.Sprint(err))
			must.StrContains(t, err, tc.err)
			must.Eq(t, tc.warning != "", strings.Contains(warning, "interrupted"), must.Sprint(warning))
			must.StrContains(t, warning, tc.warning)
		})
	}
}

func TestAllocation_EndNeedsEval(t *testing.T) {
	ci.Parallel(t)
	const running, complete = AllocClientStatusRunning, AllocClientStatusComplete
	update := func(killed bool) *Allocation {
		return &Allocation{ClientStatus: complete, TaskStates: settleAlloc("", 0, 0, "", complete, killed).TaskStates}
	}
	runs := settleAlloc("a", 1, 1, AllocDesiredStatusRun, running, false)
	stopped := settleAlloc("a", 0, 1, AllocDesiredStatusStop, running, false)
	next, service, other := stopped.Job.Copy(), stopped.Job.Copy(), stopped.Job.Copy()
	next.Version, service.Type, other.TaskGroups[0].Name = 2, JobTypeService, "other"

	must.True(t, stopped.EndNeedsEval(update(false), stopped.Job))
	must.False(t, runs.EndNeedsEval(update(false), runs.Job))
	must.False(t, stopped.EndNeedsEval(update(true), stopped.Job))
	// The client stopped it, and nobody had asked for it
	must.True(t, runs.EndNeedsEval(update(true), runs.Job))
	must.False(t, runs.EndNeedsEval(update(true), other))
	must.False(t, settleAlloc("a", 0, 1, AllocDesiredStatusRun, complete, true).EndNeedsEval(update(true), runs.Job))
	must.False(t, settleAlloc("a", 0, 1, AllocDesiredStatusStop, complete, false).EndNeedsEval(update(false), stopped.Job))
	for _, job := range []*Job{nil, next, service, other} {
		must.False(t, stopped.EndNeedsEval(update(false), job))
	}
	must.Eq(t, running, stopped.ClientStatus)
	must.Eq(t, TaskStateRunning, stopped.TaskStates["web"].State)
}

// The last run of a task counts: one that was killed and restarted before is not killed. The
// reason comes before the kill, and one that comes later does not count.
func TestTaskState_stoppedFromOutside(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		events []string
		want   bool
	}{
		{nil, false},
		{[]string{TaskStarted, TaskKilling, TaskTerminated, TaskKilled}, true},
		{[]string{TaskStarted, TaskKilling}, true},
		{[]string{TaskReceived, TaskKilling, TaskKilled}, true},
		{[]string{TaskStarted, TaskTerminated, TaskRestarting, TaskKilling}, true},
		{[]string{TaskStarted, TaskTerminated}, false},
		{[]string{TaskStarted, TaskKilled, TaskStarted, TaskTerminated}, false},
		{[]string{TaskStarted, TaskSiblingFailed, TaskKilling, TaskTerminated, TaskKilled}, false},
		{[]string{TaskStarted, TaskLeaderDead, TaskKilling, TaskTerminated, TaskKilled}, false},
		{[]string{TaskStarted, TaskMainDead, TaskKilling, TaskTerminated, TaskKilled}, false},
		{[]string{TaskStarted, TaskKilling, TaskSiblingFailed, TaskTerminated, TaskKilled}, true},
	} {
		ts := &TaskState{State: TaskStateDead}
		for _, event := range tc.events {
			ts.Events = append(ts.Events, NewTaskEvent(event))
		}
		must.Eq(t, tc.want, ts.stoppedFromOutside(), must.Sprint(tc.events))
	}
}
