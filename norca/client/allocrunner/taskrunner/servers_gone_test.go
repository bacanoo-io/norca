// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// slowStopHook asks somebody who does not answer when the task has ended.
type slowStopHook struct{ answer chan struct{} }

func (slowStopHook) Name() string { return "slow_stop" }

func (h slowStopHook) Stop(context.Context, *interfaces.TaskStopRequest, *interfaces.TaskStopResponse) error {
	<-h.answer
	return nil
}

// The kill of a task waits for its stop hooks. It does not when the client is disconnected: the
// next task is to be killed.
func TestTaskRunner_Kill_ServersGone(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.BatchAlloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Driver, task.Config = "mock_driver", map[string]any{"run_for": "10m"}
	conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
	defer cleanup()
	gone, hook := make(chan struct{}), slowStopHook{answer: make(chan struct{})}
	conf.ServersGoneCh = gone
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	tr.runnerHooks = append(tr.runnerHooks, hook)
	go tr.Run()
	testWaitForTaskToStart(t, tr)

	killed := make(chan error, 1)
	go func() { killed <- tr.Kill(context.Background(), structs.NewTaskEvent("test")) }()
	select {
	case <-killed:
		t.Fatal("the kill did not wait for the stop hooks")
	case <-time.After(2 * time.Second):
	}
	close(gone)
	select {
	case err := <-killed:
		must.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the kill waits for the stop hooks")
	}
	must.Eq(t, structs.TaskStateDead, tr.TaskState().State)
	close(hook.answer)
	<-tr.WaitCh()
}
