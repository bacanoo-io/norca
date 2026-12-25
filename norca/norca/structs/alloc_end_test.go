// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// endedAllocs returns an allocation for each one in testdata/task_ends.json, with the states that
// a real client reported of its tasks, and how its work ended: "done", "failed" or "stopped".
// TestAllocRunner_TaskEnds in client/allocrunner makes the file and holds the client to it.
func endedAllocs(t *testing.T) (ended map[string]*Allocation, work map[string]string) {
	var stored []struct {
		Name, Work, Client string
		Tasks              []struct {
			Name, Hook, State                string
			Sidecar, Leader, Started, Failed bool
			Events                           []string
		}
	}
	raw, err := os.ReadFile("testdata/task_ends.json")
	must.NoError(t, err)
	must.NoError(t, json.Unmarshal(raw, &stored))
	ended, work = map[string]*Allocation{}, map[string]string{}
	for _, end := range stored {
		group := &TaskGroup{Name: "web", Count: 2}
		alloc := &Allocation{ID: "ended", Name: AllocName("job", "web", 0), JobID: "job", TaskGroup: "web", CreateIndex: 1,
			Job:           &Job{ID: "job", Version: 1, Type: JobTypeBatch, TaskGroups: []*TaskGroup{group}},
			DesiredStatus: AllocDesiredStatusRun, ClientStatus: end.Client, TaskStates: map[string]*TaskState{}}
		for _, told := range end.Tasks {
			task := &Task{Name: told.Name, Leader: told.Leader}
			if told.Hook != "" {
				task.Lifecycle = &TaskLifecycleConfig{Hook: told.Hook, Sidecar: told.Sidecar}
			}
			group.Tasks = append(group.Tasks, task)
			state := &TaskState{State: told.State, Failed: told.Failed, FinishedAt: time.Now()}
			if told.Started {
				state.StartedAt = time.Now()
			}
			for _, kind := range told.Events {
				event := NewTaskEvent(kind)
				if code, ok := strings.CutPrefix(kind, TaskTerminated+" "); ok {
					event = NewTaskEvent(TaskTerminated)
					_, err := fmt.Sscan(code, &event.ExitCode)
					must.NoError(t, err)
				}
				state.Events = append(state.Events, event)
			}
			alloc.TaskStates[told.Name] = state
		}
		ended[end.Name], work[end.Name] = alloc, end.Work
	}
	must.MapNotEmpty(t, ended)
	return ended, work
}

// In a group that does not do interrupted work again, how the work of an allocation ended tells
// what became of it: the leader decides, or the main tasks without one. That is so also when the
// client has dropped the events before the last run of a task, and when it has noted the signal
// only after the task had ended of it, which is by chance.
func TestAllocation_HowItEnded(t *testing.T) {
	ci.Parallel(t)
	ended, work := endedAllocs(t)
	for name, alloc := range ended {
		job, want := alloc.Job, work[name]
		job.TaskGroups[0].ReschedulePolicy = &ReschedulePolicy{Attempts: 1, Interval: time.Hour, Interrupted: RescheduleInterruptedFail}
		short := alloc.Copy()
		for _, state := range short.TaskStates {
			run := 0
			for i, event := range state.Events {
				if event.Type == TaskStarted || event.Type == TaskRestarting {
					run = i + 1
				}
			}
			state.Events = state.Events[run:]
		}
		variants := []*Allocation{alloc, short}
		for late := 1; late <= 2; late++ {
			next := alloc.Copy()
			for _, state := range next.TaskStates {
				signal := slices.IndexFunc(state.Events, func(e *TaskEvent) bool { return e.Type == TaskKilling })
				if signal >= 0 && signal == len(state.Events)-3 && state.Events[signal+2].Type == TaskKilled {
					event := state.Events[signal]
					state.Events = slices.Insert(slices.Delete(state.Events, signal, signal+1), signal+late, event)
				}
			}
			variants = append(variants, next)
		}
		for i, alloc := range variants {
			for _, desired := range []string{AllocDesiredStatusRun, AllocDesiredStatusStop, AllocDesiredStatusEvict} {
				alloc.DesiredStatus = desired
				what, runs := must.Sprintf("%s, desired %s, variant %d", name, desired, i), desired == AllocDesiredStatusRun
				must.Eq(t, want == "done", alloc.DidWork(job), what)
				must.Eq(t, want == "failed", alloc.failedByItself(), what)
				must.Eq(t, want == "stopped" && runs, alloc.StoppedByClient(job), what)
				must.Eq(t, want == "stopped", alloc.Interrupted(job), what)
				must.Eq(t, want == "failed" && !runs, alloc.StoppedStillDue(job), what)
			}
		}
	}
}

// What became of the last run of a task. The orders of the client are in testdata/task_ends.json;
// these are for one rule each.
func TestTaskState_lastRun(t *testing.T) {
	ci.Parallel(t)
	const ok, bad = TaskTerminated, "exit 1"
	for _, tc := range []struct {
		want   string
		events []string
	}{
		{taskNeverStarted, nil},
		{taskNeverStarted, []string{TaskReceived, TaskSetup}},
		{taskStoppedOutside, []string{TaskReceived, TaskKilling}},
		{taskStoppedInside, []string{TaskReceived, TaskSiblingFailed, TaskKilling}},
		{taskStillRuns, []string{TaskStarted}},
		{taskStillRuns, []string{TaskStarted, bad, TaskRestarting}},
		{taskStillRuns, []string{TaskStarted, TaskSiblingFailed}},
		{taskSucceeded, []string{TaskStarted, ok}},
		{taskFailed, []string{TaskStarted, bad}},
		// A signal after the end changes nothing, and Killed is told of a run that the kill ended
		{taskSucceeded, []string{TaskStarted, ok, TaskKilling}},
		{taskSucceeded, []string{TaskStarted, ok, TaskSiblingFailed, TaskKilling}},
		{taskFailed, []string{TaskStarted, bad, TaskKilling}},
		{taskStoppedOutside, []string{TaskStarted, ok, TaskKilling, TaskKilled}},
		{taskStoppedOutside, []string{TaskStarted, ok, TaskKilled}},
		{taskStoppedOutside, []string{TaskStarted, TaskKilling, ok, TaskKilled, TaskKilling}},
		// The reason comes before the signal
		{taskStoppedOutside, []string{TaskStarted, TaskKilling}},
		{taskStoppedOutside, []string{TaskStarted, TaskKilling, TaskSiblingFailed, TaskKilling, ok, TaskKilled}},
		{taskStoppedInside, []string{TaskStarted, TaskSiblingFailed, TaskKilling, ok, TaskKilled}},
		{taskStoppedInside, []string{TaskStarted, TaskLeaderDead, TaskKilling, ok, TaskKilled}},
		{taskStoppedInside, []string{TaskStarted, TaskMainDead, TaskKilling, ok, TaskKilled}},
		{taskStoppedInside, []string{TaskSiblingFailed, TaskKilling, TaskStarted, ok, TaskKilled}},
		// A new run
		{taskSucceeded, []string{TaskStarted, bad, TaskRestarting, TaskStarted, ok}},
		{taskStoppedOutside, []string{TaskStarted, bad, TaskRestarting, TaskKilling}},
		{taskStoppedInside, []string{TaskStarted, bad, TaskRestarting, TaskSiblingFailed, TaskKilling}},
		{taskStoppedOutside, []string{TaskStarted, TaskRestartSignal, ok, TaskRestarting, TaskStarted, TaskKilling, ok, TaskKilled}},
	} {
		for _, dropped := range []bool{false, true} {
			state := &TaskState{}
			if i := slices.Index(tc.events, TaskStarted); i >= 0 {
				state.StartedAt = time.Now()
				if dropped && i == 0 {
					tc.events = tc.events[1:]
				}
			}
			for _, kind := range tc.events {
				event := NewTaskEvent(kind)
				if kind == bad {
					event = NewTaskEvent(TaskTerminated).SetExitCode(1)
				}
				state.Events = append(state.Events, event)
			}
			must.Eq(t, tc.want, state.lastRun(), must.Sprintf("%v, start dropped %v", tc.events, dropped))
			state.Failed = true
			must.Eq(t, taskFailed, state.lastRun())
		}
	}
	must.Eq(t, taskNeverStarted, (*TaskState)(nil).lastRun())
}

// The rules of the servers for the end of an allocation before a group could say that interrupted
// work is not done again, as they were.

func firstEndedByItself(ts *TaskState) bool {
	if ts == nil || !ts.Successful() {
		return false
	}
	for i := len(ts.Events) - 1; i >= 0; i-- {
		switch event := ts.Events[i]; event.Type {
		case TaskKilled, TaskRestarting, TaskStarted:
			return false
		case TaskTerminated:
			return event.ExitCode == 0 && event.Signal == 0
		}
	}
	return false
}

func firstWasKilled(ts *TaskState) bool {
	if ts == nil || ts.State != TaskStateDead {
		return false
	}
	for i := len(ts.Events) - 1; i >= 0; i-- {
		switch ts.Events[i].Type {
		case TaskKilled, TaskKilling:
			return true
		case TaskStarted:
			return false
		}
	}
	return false
}

func firstRanSuccessfully(a *Allocation) bool {
	if len(a.TaskStates) == 0 {
		return false
	}
	allSuccess := true
	for _, state := range a.TaskStates {
		allSuccess = allSuccess && state.Successful()
	}
	if !allSuccess {
		return false
	}
	var group *TaskGroup
	if a.Job != nil {
		group = a.Job.LookupTaskGroup(a.TaskGroup)
	}
	if group == nil {
		return false
	}
	ended := true
	for _, task := range group.Tasks {
		if task.Leader {
			return firstEndedByItself(a.TaskStates[task.Name])
		}
		if task.IsMain() {
			ended = ended && firstEndedByItself(a.TaskStates[task.Name])
		}
	}
	return ended
}

func firstDidWork(a *Allocation, job *Job) bool {
	return job != nil && job.Type == JobTypeBatch && a.Job != nil &&
		a.Job.Version >= job.Version && a.Job.CreateIndex >= job.CreateIndex &&
		a.ClientStatus == AllocClientStatusComplete && firstRanSuccessfully(a)
}

func firstEndNeedsEval(a, update *Allocation, job *Job) bool {
	ended := *a
	ended.ClientStatus, ended.TaskStates = update.ClientStatus, update.TaskStates
	if job == nil || job.LookupTaskGroup(a.TaskGroup) == nil {
		return false
	}
	if firstStoppedByClient(&ended) {
		return !firstStoppedByClient(a)
	}
	return a.ServerTerminalStatus() && !firstDidWork(a, job) && firstDidWork(&ended, job)
}

func firstStoppedByClient(a *Allocation) bool {
	if a.DesiredStatus != AllocDesiredStatusRun || a.ClientStatus != AllocClientStatusComplete || a.Job == nil {
		return false
	}
	group := a.Job.LookupTaskGroup(a.TaskGroup)
	if group == nil || firstRanSuccessfully(a) {
		return false
	}
	for _, task := range group.Tasks {
		if (task.Leader || task.IsMain()) && firstWasKilled(a.TaskStates[task.Name]) {
			return true
		}
	}
	return false
}

// Without interrupted = "fail" the end of an allocation means what it always did, for each job
// type: the comparison is with the functions above.
func TestAllocation_HowItEnded_Default(t *testing.T) {
	ci.Parallel(t)
	ended, _ := endedAllocs(t)
	policies := []*ReschedulePolicy{nil}
	for _, interrupted := range []string{"", RescheduleInterruptedRerun} {
		policies = append(policies,
			&ReschedulePolicy{Interrupted: interrupted},
			&ReschedulePolicy{Attempts: 1, Interval: time.Hour, Delay: time.Minute, DelayFunction: "constant", Interrupted: interrupted},
			&ReschedulePolicy{Unlimited: true, Delay: time.Minute, DelayFunction: "constant", Interrupted: interrupted})
	}
	compared, stopped, evals := 0, 0, 0
	compare := func(what string, alloc *Allocation, job *Job) {
		before := alloc.Copy()
		before.ClientStatus = AllocClientStatusRunning
		for _, state := range before.TaskStates {
			state.State, state.Failed, state.Events = TaskStateRunning, false, []*TaskEvent{NewTaskEvent(TaskStarted)}
		}
		must.Eq(t, firstRanSuccessfully(alloc), alloc.RanSuccessfully(), must.Sprint(what))
		must.Eq(t, firstDidWork(alloc, job), alloc.DidWork(job), must.Sprint(what))
		must.Eq(t, firstStoppedByClient(alloc), alloc.StoppedByClient(job), must.Sprint(what))
		for _, a := range []*Allocation{before, alloc} {
			must.Eq(t, firstEndNeedsEval(a, alloc, job), a.EndNeedsEval(alloc, job), must.Sprint(what))
		}
		must.False(t, alloc.Interrupted(job) || alloc.FailedForGood(job) || alloc.StoppedStillDue(job), must.Sprint(what))
		if job != nil {
			must.MapEmpty(t, SettleBatch(job, map[string]*Allocation{alloc.ID: alloc}).Held(), must.Sprint(what))
		}
		compared++
		if firstStoppedByClient(alloc) {
			stopped++
		}
		if firstEndNeedsEval(before, alloc, job) {
			evals++
		}
	}
	for name, alloc := range ended {
		for _, kind := range []string{JobTypeBatch, JobTypeSysBatch, JobTypeService, JobTypeSystem} {
			for i, policy := range policies {
				for _, desired := range []string{AllocDesiredStatusRun, AllocDesiredStatusStop, AllocDesiredStatusEvict} {
					for _, client := range []string{alloc.ClientStatus, AllocClientStatusComplete, AllocClientStatusLost} {
						alloc := alloc.Copy()
						alloc.Job.Type, alloc.Job.TaskGroups[0].ReschedulePolicy = kind, policy
						alloc.DesiredStatus, alloc.ClientStatus = desired, client
						next := alloc.Job.Copy()
						next.Version++
						what := fmt.Sprintf("%s, %s, policy %d, desired %s, client %s", name, kind, i, desired, client)
						compare(what, alloc, alloc.Job)
						compare(what+", new version", alloc, next)
						compare(what+", no job", alloc, nil)
					}
				}
			}
			// The setting is for batch jobs
			if kind != JobTypeBatch {
				alloc := alloc.Copy()
				alloc.Job.Type, alloc.Job.TaskGroups[0].ReschedulePolicy = kind, &ReschedulePolicy{Interrupted: RescheduleInterruptedFail}
				compare(name+", "+kind+", fail", alloc, alloc.Job)
			}
		}
	}
	must.Positive(t, stopped)
	must.Positive(t, evals)
	t.Logf("compared %d, stopped by the client %d, with an evaluation %d", compared, stopped, evals)
}
