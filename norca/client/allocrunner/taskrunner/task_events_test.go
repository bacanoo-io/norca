// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The client keeps the last events of a task. Where interrupted work is not done again it
// keeps the first reason for which it kills the task too, and only there.
func TestAppendTaskEvent_KeepsReason(t *testing.T) {
	ci.Parallel(t)
	const reason, again = structs.TaskSiblingFailed, structs.TaskRestarting
	for _, tc := range []struct {
		name string
		keep bool
		told []string
		want []string
	}{
		{"interrupted work is done again", false, []string{"a", reason, "b", "c", "d", "e"}, []string{"c", "d", "e"}},
		{"it is not", true, []string{"a", reason, "b", "c", "d", "e"}, []string{reason, "d", "e"}},
		{"it is not, two reasons", true, []string{"a", reason, structs.TaskMainDead, "c", "d", "e"}, []string{reason, "d", "e"}},
		{"it is not, no reason", true, []string{"a", "b", again, "c", "d", "e"}, []string{"c", "d", "e"}},
		{"the reason is not old", true, []string{"a", "b", "c", reason}, []string{"b", "c", reason}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := structs.NewTaskState()
			for _, kind := range tc.told {
				appendTaskEvent(state, structs.NewTaskEvent(kind), 3, tc.keep)
			}
			var got []string
			for _, event := range state.Events {
				got = append(got, event.Type)
			}
			must.Eq(t, tc.want, got)
		})
	}
}

func TestTaskRunner_holdsInterrupted(t *testing.T) {
	ci.Parallel(t)
	for _, jobType := range []string{structs.JobTypeBatch, structs.JobTypeService} {
		for _, interrupted := range []string{"", structs.RescheduleInterruptedRerun, structs.RescheduleInterruptedFail} {
			group := &structs.TaskGroup{Name: "web", ReschedulePolicy: &structs.ReschedulePolicy{Interrupted: interrupted}}
			alloc := &structs.Allocation{TaskGroup: "web", Job: &structs.Job{Type: jobType, TaskGroups: []*structs.TaskGroup{group}}}
			tr := &TaskRunner{alloc: alloc}
			must.Eq(t, jobType == structs.JobTypeBatch && interrupted == structs.RescheduleInterruptedFail, tr.holdsInterrupted(),
				must.Sprintf("%s, %q", jobType, interrupted))
		}
	}
	must.False(t, (&TaskRunner{alloc: &structs.Allocation{}}).holdsInterrupted())
}
