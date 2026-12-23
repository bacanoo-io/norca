// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"os"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/shoenig/test/must"
)

// A new version of a job changes the restart policy and the kill timeout of a task. The
// scheduler updates the allocation in place, so the running task has to take them.
func TestTaskRunner_UpdateInPlace(t *testing.T) {
	ci.Parallel(t)
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding SR6-011")
	}
	alloc := mock.Alloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Driver = "mock_driver"
	task.Config = map[string]any{"run_for": "100s"}
	task.KillTimeout = time.Second
	task.RestartPolicy = alloc.Job.TaskGroups[0].RestartPolicy.Copy()
	task.RestartPolicy.Attempts = 0
	tr, _, cleanup := runTestTaskRunner(t, alloc, task.Name)
	defer cleanup()
	testWaitForTaskToStart(t, tr)

	update := alloc.Copy()
	update.Job = alloc.Job.Copy()
	changed := update.Job.TaskGroups[0].Tasks[0]
	changed.KillTimeout = 20 * time.Second
	changed.RestartPolicy = task.RestartPolicy.Copy()
	changed.RestartPolicy.Attempts = 5
	tr.Update(update)
	time.Sleep(200 * time.Millisecond) // the update hooks

	must.Eq(t, 20*time.Second, tr.Task().KillTimeout)
	if got := tr.restartTracker.GetPolicy().Attempts; got != 5 {
		t.Errorf("the task restarts %d times, the job says 5", got)
	}
	if got := tr.getDriverHandle().killTimeout; got != 20*time.Second {
		t.Errorf("the task gets %v to end, the job says 20s", got)
	}
}
