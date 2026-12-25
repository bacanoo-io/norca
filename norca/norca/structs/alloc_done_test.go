// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// The work of an allocation is done when its main tasks, or its leader, ended with exit
// code 0 before the client killed them. How the client ends the other tasks makes no
// difference, but none may have failed.
func TestAllocation_RanSuccessfully(t *testing.T) {
	ci.Parallel(t)
	state := func(events ...*TaskEvent) *TaskState {
		return &TaskState{State: TaskStateDead, Events: events}
	}
	started, killing, killed := NewTaskEvent(TaskStarted), NewTaskEvent(TaskKilling), NewTaskEvent(TaskKilled)
	exit := func(code int) *TaskEvent { return NewTaskEvent(TaskTerminated).SetExitCode(code) }
	finished := state(started, exit(0))
	stopped := state(started, killing, exit(143), killed)
	answered := state(started, killing, exit(0), killed)
	failed := state(started, exit(1))
	failed.Failed = true
	running := &TaskState{State: TaskStateRunning, Events: []*TaskEvent{started}}

	group := func(leader bool) *TaskGroup {
		return &TaskGroup{Name: "web", Tasks: []*Task{
			{Name: "prestart", Lifecycle: &TaskLifecycleConfig{Hook: TaskLifecycleHookPrestart}},
			{Name: "sidecar", Lifecycle: &TaskLifecycleConfig{Hook: TaskLifecycleHookPoststart, Sidecar: true}},
			{Name: "main", Leader: leader},
			{Name: "second"},
			{Name: "poststop", Lifecycle: &TaskLifecycleConfig{Hook: TaskLifecycleHookPoststop}},
		}}
	}
	for _, tc := range []struct {
		name   string
		leader bool
		change map[string]*TaskState // of an allocation whose tasks all finished
		counts []string              // the tasks with kill_exit_done
		want   bool
	}{
		{name: "all finished", want: true},
		{name: "sidecar killed after the main tasks", change: map[string]*TaskState{"sidecar": stopped}, want: true},
		{name: "one main task killed", change: map[string]*TaskState{"second": stopped}},
		{name: "exit code 0 on the signal", change: map[string]*TaskState{"main": state(started, killing, exit(0), killed)}},
		{name: "killed after its end", change: map[string]*TaskState{"main": state(started, exit(0), killing)}, want: true},
		{name: "ended in the shutdown delay", change: map[string]*TaskState{"main": state(started, killing, NewTaskEvent(TaskWaitingShuttingDownDelay), exit(0))}, want: true},
		{name: "exit code 143 without the event", change: map[string]*TaskState{"main": state(started, exit(143))}},
		{name: "ended by a signal", change: map[string]*TaskState{"main": state(started, NewTaskEvent(TaskTerminated).SetSignal(9))}},
		{name: "never started", change: map[string]*TaskState{"main": state(killing)}},
		{name: "finished after a restart", change: map[string]*TaskState{"main": state(started, exit(1), NewTaskEvent(TaskRestarting), started, exit(0))}, want: true},
		{name: "killed after a restart", change: map[string]*TaskState{"main": state(started, exit(1), NewTaskEvent(TaskRestarting), started, killing, exit(1), killed)}},
		{name: "killed while it waited for a restart", change: map[string]*TaskState{"main": state(started, exit(1), NewTaskEvent(TaskRestarting), killing)}},
		{name: "killed while it restarted on request", change: map[string]*TaskState{"main": state(started, NewTaskEvent(TaskRestartSignal), exit(0), NewTaskEvent(TaskRestarting), killing)}},
		{name: "lost its end after a restart", change: map[string]*TaskState{"main": state(started, exit(0), NewTaskEvent(TaskRestarting), started)}},
		{name: "still running", change: map[string]*TaskState{"main": running}},
		{name: "poststop failed", change: map[string]*TaskState{"poststop": failed}},
		{name: "poststop still running", change: map[string]*TaskState{"poststop": running}},
		{name: "main task without a state", change: map[string]*TaskState{"main": nil}},
		{name: "leader finished", leader: true, change: map[string]*TaskState{"second": stopped}, want: true},
		{name: "leader killed", leader: true, change: map[string]*TaskState{"main": stopped}},
		{name: "exit code 0 on the signal counts", counts: []string{"main"}, change: map[string]*TaskState{"main": answered}, want: true},
		{name: "it counts for one main task only", counts: []string{"main"}, change: map[string]*TaskState{"main": answered, "second": answered}},
		{name: "it counts for both main tasks", counts: []string{"main", "second"}, change: map[string]*TaskState{"main": answered, "second": answered}, want: true},
		{name: "it counts for the leader", leader: true, counts: []string{"main"}, change: map[string]*TaskState{"main": answered, "second": stopped}, want: true},
		{name: "it counts, but the exit code is not 0", counts: []string{"main"}, change: map[string]*TaskState{"main": stopped}},
		{name: "it counts, but the task was killed by force", counts: []string{"main"}, change: map[string]*TaskState{"main": state(started, killing, exit(137).SetSignal(9), killed)}},
		{name: "it counts, but a signal ended the task", counts: []string{"main"}, change: map[string]*TaskState{"main": state(started, killing, exit(0).SetSignal(9), killed)}},
		// The client marks such a task as failed: the events alone do not tell it
		{name: "the driver could not learn the exit, not failed", change: map[string]*TaskState{"main": state(started, exit(0).SetExitMessage(errors.New("connection lost")))}, want: true},
		{name: "the driver could not learn the exit, failed", change: map[string]*TaskState{"main": {State: TaskStateDead, Failed: true, Events: []*TaskEvent{started, exit(0).SetExitMessage(errors.New("connection lost"))}}}},
		{name: "it counts, but the driver could not learn the exit", counts: []string{"main"}, change: map[string]*TaskState{"main": state(started, killing, exit(0).SetExitMessage(errors.New("connection lost")), killed)}},
		{name: "it counts, but the memory was at its end", counts: []string{"main"}, change: map[string]*TaskState{"main": state(started, killing, exit(0).SetOOMKilled(true), killed)}},
		{name: "it counts, but the task never started", counts: []string{"main"}, change: map[string]*TaskState{"main": state(killing, killed)}},
		{name: "it counts, but the task was to restart", counts: []string{"main"}, change: map[string]*TaskState{"main": state(started, exit(0), NewTaskEvent(TaskRestarting), killing, killed)}},
		{name: "it counts, but the end of this run is unknown", counts: []string{"main"}, change: map[string]*TaskState{"main": state(started, exit(0), NewTaskEvent(TaskRestarting), started, killing, killed)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Allocation{TaskGroup: "web", Job: &Job{TaskGroups: []*TaskGroup{group(tc.leader)}}, TaskStates: map[string]*TaskState{}}
			for _, task := range a.Job.TaskGroups[0].Tasks {
				task.KillExitDone = slices.Contains(tc.counts, task.Name)
				a.TaskStates[task.Name] = finished
			}
			for name, s := range tc.change {
				if s == nil {
					delete(a.TaskStates, name)
					continue
				}
				a.TaskStates[name] = s
			}
			must.Eq(t, tc.want, a.RanSuccessfully())
			a.TaskStates = nil
			must.False(t, a.RanSuccessfully())
		})
	}
}

// Only work that has an end can be done.
func TestTask_Validate_KillExitDone(t *testing.T) {
	ci.Parallel(t)
	for jobType, valid := range map[string]bool{JobTypeBatch: true, JobTypeSysBatch: true, JobTypeService: false, JobTypeSystem: false} {
		task := &Task{Name: "main", Driver: "docker", Resources: DefaultResources(), LogConfig: DefaultLogConfig(), KillExitDone: true}
		err := task.Validate(jobType, &TaskGroup{EphemeralDisk: DefaultEphemeralDisk()})
		if valid {
			must.NoError(t, err, must.Sprint(jobType))
			continue
		}
		must.ErrorContains(t, err, "kill_exit_done can only be set in batch and sysbatch jobs")
	}
}
