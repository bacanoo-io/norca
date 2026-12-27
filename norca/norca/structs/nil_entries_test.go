// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func TestCheckNilEntries(t *testing.T) {
	ci.Parallel(t)

	job := func(change func(j *Job, tg *TaskGroup, task *Task)) *Job {
		task := &Task{Name: "web", Resources: &Resources{}, Config: map[string]any{"args": []any{nil}, "none": nil}}
		tg := &TaskGroup{Name: "web", Tasks: []*Task{task}}
		j := &Job{ID: "example", TaskGroups: []*TaskGroup{tg}, SubmitTime: time.Now().UnixNano()}
		change(j, tg, task)
		return j
	}
	cases := []struct {
		name string
		v    any
		want string // the path of the empty entry
	}{
		{"nothing is empty", job(func(*Job, *TaskGroup, *Task) {}), ""},
		{"nil job", (*Job)(nil), ""},
		{"group", job(func(j *Job, _ *TaskGroup, _ *Task) { j.TaskGroups = append(j.TaskGroups, nil) }), "TaskGroups[1]"},
		{"task", job(func(_ *Job, tg *TaskGroup, _ *Task) { tg.Tasks = append(tg.Tasks, nil) }), "TaskGroups[0].Tasks[1]"},
		{"constraint", job(func(j *Job, _ *TaskGroup, _ *Task) { j.Constraints = []*Constraint{nil} }), "Constraints[0]"},
		{"group network", job(func(_ *Job, tg *TaskGroup, _ *Task) { tg.Networks = Networks{nil} }), "TaskGroups[0].Networks[0]"},
		{"volume of a map", job(func(_ *Job, tg *TaskGroup, _ *Task) { tg.Volumes = map[string]*VolumeRequest{"data": nil} }), `TaskGroups[0].Volumes["data"]`},
		{"device", job(func(_ *Job, _ *TaskGroup, task *Task) { task.Resources.Devices = ResourceDevices{nil} }), "TaskGroups[0].Tasks[0].Resources.Devices[0]"},
		{"scaling policy", job(func(_ *Job, _ *TaskGroup, task *Task) { task.ScalingPolicies = []*ScalingPolicy{nil} }), "TaskGroups[0].Tasks[0].ScalingPolicies[0]"},
		{"list in a map", map[string][]*NodeEvent{"a": {{}, nil}}, `["a"][1]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckNilEntries(tc.v)
			if tc.want == "" {
				must.NoError(t, err)
				return
			}
			must.EqError(t, err, "empty entry: "+tc.want)
		})
	}
}
