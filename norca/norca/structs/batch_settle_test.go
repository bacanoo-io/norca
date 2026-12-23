// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"maps"
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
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
			done, double := SettleBatch(settleAlloc("", 0, 0, "", "", false).Job, allocs)
			must.Eq(t, tc.done, slices.Sorted(maps.Keys(done)))
			must.Eq(t, tc.double, slices.Sorted(maps.Keys(double)))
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

// The last run of a task counts: one that was killed and restarted before is not killed.
func TestTaskState_wasKilled(t *testing.T) {
	ci.Parallel(t)
	state := func(events ...string) *TaskState {
		ts := &TaskState{State: TaskStateDead}
		for _, event := range events {
			ts.Events = append(ts.Events, NewTaskEvent(event))
		}
		return ts
	}
	var none *TaskState
	must.False(t, none.wasKilled())
	must.True(t, state(TaskStarted, TaskKilling, TaskTerminated, TaskKilled).wasKilled())
	must.True(t, state(TaskStarted, TaskTerminated, TaskRestarting, TaskKilling).wasKilled())
	must.False(t, state(TaskStarted, TaskTerminated).wasKilled())
	must.False(t, state(TaskStarted, TaskKilled, TaskStarted, TaskTerminated).wasKilled())
}
