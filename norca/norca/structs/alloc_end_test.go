// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// What became of an allocation whose tasks ended is told by how its work ended: the leader
// decides, or the main tasks without one. Each row has the end of each task as its client
// reports it, by the order of the events.
func TestAllocation_HowItEnded(t *testing.T) {
	ci.Parallel(t)
	type end string
	const (
		ok       end = "ended 0"
		failed   end = "failed by itself"
		killed   end = "killed from outside"
		sibling  end = "killed because a sibling failed"
		leader   end = "killed because the leader ended"
		mainDead end = "killed because the main tasks ended"
		both     end = "killed from outside, and a sibling failed before it had ended"
		failsNow end = "its client killed it as failed"
		stopping end = "it still stops, and a sibling failed since"
	)
	events := map[end][]string{
		ok:       {TaskStarted, TaskTerminated},
		failed:   {TaskStarted, TaskTerminated, TaskNotRestarting},
		killed:   {TaskStarted, TaskKilling, TaskTerminated, TaskKilled},
		sibling:  {TaskStarted, TaskSiblingFailed, TaskKilling, TaskTerminated, TaskKilled},
		leader:   {TaskStarted, TaskLeaderDead, TaskKilling, TaskTerminated, TaskKilled},
		mainDead: {TaskStarted, TaskMainDead, TaskKilling, TaskTerminated, TaskKilled},
		both:     {TaskStarted, TaskKilling, TaskSiblingFailed, TaskTerminated, TaskKilled},
		failsNow: {TaskStarted, TaskKilling, TaskTerminated, TaskKilled},
		stopping: {TaskStarted, TaskKilling, TaskSiblingFailed},
	}
	roles := map[string]*TaskLifecycleConfig{
		"prestart":          {Hook: TaskLifecycleHookPrestart},
		"prestart sidecar":  {Hook: TaskLifecycleHookPrestart, Sidecar: true},
		"poststart":         {Hook: TaskLifecycleHookPoststart},
		"poststart sidecar": {Hook: TaskLifecycleHookPoststart, Sidecar: true},
		"poststop":          {Hook: TaskLifecycleHookPoststop},
	}
	const done, itself, outside = "done", "failed by itself", "stopped from outside"

	cases := []struct {
		tasks map[string]end
		want  string
	}{
		// The leader
		{map[string]end{"leader": ok, "main": leader}, done},
		{map[string]end{"leader": failed, "main": sibling}, itself},
		{map[string]end{"leader": killed, "main": killed}, outside},
		{map[string]end{"leader": sibling, "main": failed}, itself},
		{map[string]end{"leader": killed, "main": failed}, outside}, // it lost its leader
		{map[string]end{"leader": ok, "main": leader, "poststop": failed}, itself},
		{map[string]end{"leader": killed, "main": leader, "poststop": failed}, outside},
		{map[string]end{"leader": failsNow, "main": sibling, "poststop": failed}, itself},
		// Main tasks
		{map[string]end{"main": ok, "main 2": ok}, done},
		{map[string]end{"main": failed, "main 2": sibling}, itself},
		{map[string]end{"main": killed, "main 2": killed}, outside},
		{map[string]end{"main": failed, "main 2": killed}, itself},
		{map[string]end{"main": ok, "main 2": killed}, outside},
		{map[string]end{"main": failsNow, "main 2": sibling}, itself},
		// The task that runs before
		{map[string]end{"prestart": ok, "main": ok}, done},
		{map[string]end{"prestart": failed, "main": sibling}, itself},
		{map[string]end{"prestart": killed, "main": killed}, outside},
		{map[string]end{"prestart": sibling, "main": sibling, "prestart sidecar": failed}, itself},
		{map[string]end{"prestart": failed, "main": both}, outside},
		// The sidecars, which the client kills after the main tasks
		{map[string]end{"prestart sidecar": ok, "main": ok}, done},
		{map[string]end{"prestart sidecar": mainDead, "main": ok}, done},
		{map[string]end{"prestart sidecar": failed, "main": sibling}, itself},
		{map[string]end{"prestart sidecar": killed, "main": killed}, outside},
		{map[string]end{"prestart sidecar": sibling, "main": failed}, itself},
		{map[string]end{"prestart sidecar": failed, "main": both}, outside},
		{map[string]end{"prestart sidecar": failed, "main": stopping}, outside},
		{map[string]end{"poststart sidecar": ok, "main": ok}, done},
		{map[string]end{"poststart sidecar": mainDead, "main": ok}, done},
		{map[string]end{"poststart sidecar": failed, "main": sibling}, itself},
		{map[string]end{"poststart sidecar": killed, "main": killed}, outside},
		{map[string]end{"poststart sidecar": sibling, "main": failed}, itself},
		{map[string]end{"poststart sidecar": failed, "main": both}, outside},
		// The task that runs beside
		{map[string]end{"poststart": ok, "main": ok}, done},
		{map[string]end{"poststart": failed, "main": sibling}, itself},
		{map[string]end{"poststart": killed, "main": killed}, outside},
		{map[string]end{"poststart": sibling, "main": failed}, itself},
		{map[string]end{"poststart": failed, "main": both}, outside},
		{map[string]end{"poststart": failed, "main": ok}, itself},
		// The task that runs after. Nobody kills it for a sibling
		{map[string]end{"poststop": ok, "main": ok}, done},
		{map[string]end{"poststop": ok, "main": killed}, outside},
		{map[string]end{"poststop": ok, "main": failed}, itself},
		{map[string]end{"poststop": failed, "main": ok}, itself},
		{map[string]end{"poststop": failed, "main": killed}, outside},
		{map[string]end{"poststop": failed, "main": failed}, itself},
		{map[string]end{"poststop": killed, "main": ok}, done},
		{map[string]end{"poststop": killed, "main": killed}, outside},
	}
	for _, tc := range cases {
		for _, stopped := range []bool{false, true} {
			group := &TaskGroup{Name: "g", ReschedulePolicy: &ReschedulePolicy{Attempts: 1, Interval: time.Hour, Interrupted: RescheduleInterruptedFail}}
			job := &Job{ID: "j", Type: JobTypeBatch, TaskGroups: []*TaskGroup{group}}
			alloc := &Allocation{Job: job, TaskGroup: "g", DesiredStatus: AllocDesiredStatusRun,
				ClientStatus: AllocClientStatusComplete, TaskStates: map[string]*TaskState{}}
			if stopped {
				alloc.DesiredStatus = AllocDesiredStatusStop
			}
			for name, how := range tc.tasks {
				group.Tasks = append(group.Tasks, &Task{Name: name, Leader: name == "leader", Lifecycle: roles[name]})
				state := &TaskState{State: TaskStateDead, StartedAt: time.Now(), Failed: how == failed || how == failsNow}
				if how == stopping {
					state.State = TaskStateRunning
				}
				for _, kind := range events[how] {
					event := NewTaskEvent(kind)
					if kind == TaskTerminated && how != ok {
						event.SetExitCode(1)
					}
					state.Events = append(state.Events, event)
				}
				alloc.TaskStates[name] = state
				if state.Failed {
					alloc.ClientStatus = AllocClientStatusFailed
				}
			}
			what := must.Sprintf("%v, stopped %v", tc.tasks, stopped)
			must.Eq(t, tc.want == done, alloc.DidWork(job), what)
			must.Eq(t, tc.want == itself, alloc.failedByItself(), what)
			must.Eq(t, tc.want == outside && !stopped, alloc.StoppedByClient(), what)
			must.Eq(t, tc.want == outside, alloc.Interrupted(job), what)
			must.Eq(t, tc.want == itself && stopped, alloc.StoppedStillDue(job), what)
		}
	}
}
