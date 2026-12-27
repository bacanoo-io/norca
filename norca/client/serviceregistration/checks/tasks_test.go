// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package checks

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func TestTasksOf(t *testing.T) {
	ci.Parallel(t)
	sidecar := &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart, Sidecar: true}
	group := &structs.TaskGroup{Tasks: []*structs.Task{{Name: "web"}, {Name: "side", Lifecycle: sidecar}, {Name: "other"}}}
	for _, tc := range []struct {
		name, task, service, check string
		expected                   []string
	}{
		{"task service", "side", "side", "", []string{"side"}},
		{"check names a task", "", "web", "side", []string{"side"}},
		{"service names a task", "", "side", "", []string{"side"}},
		{"no task named", "", "", "", []string{"web", "other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.expected, TasksOf(group, tc.task, &structs.Service{TaskName: tc.service}, &structs.ServiceCheck{TaskName: tc.check}))
		})
	}
}
