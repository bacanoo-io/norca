// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rawexec

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/shared/executor"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// exitedExecutor is an executor whose process has exited with a state.
type exitedExecutor struct {
	executor.Executor
	state *executor.ProcessState
}

func (e exitedExecutor) Wait(context.Context) (*executor.ProcessState, error) {
	return e.state, nil
}

// failedWaitExecutor is an executor whose Wait fails.
type failedWaitExecutor struct {
	executor.Executor
}

func (failedWaitExecutor) Wait(context.Context) (*executor.ProcessState, error) {
	return nil, errors.New("executor connection is shut down")
}

type oomCount bool

func (o oomCount) Killed() bool { return bool(o) }

func TestTaskHandle_Run_OOMKilled(t *testing.T) {
	ci.Parallel(t)

	for _, killed := range []bool{true, false} {
		h := &taskHandle{
			exec: exitedExecutor{state: &executor.ProcessState{
				Pid: 42, ExitCode: 137, Signal: 9, Time: time.Now(),
			}},
			oomKills:   oomCount(killed),
			logger:     testlog.HCLogger(t),
			taskConfig: &drivers.TaskConfig{ID: "t"},
			procState:  drivers.TaskStateRunning,
			doneCh:     make(chan struct{}),
		}
		h.run()
		res := h.TaskStatus().ExitResult
		must.Eq(t, 137, res.ExitCode)
		must.Eq(t, killed, res.OOMKilled)
	}
}

// TestTaskHandle_Run_WaitFails checks that a task whose executor wait failed
// does not exit with code 0.
func TestTaskHandle_Run_WaitFails(t *testing.T) {
	ci.Parallel(t)

	h := &taskHandle{
		exec:       failedWaitExecutor{},
		logger:     testlog.HCLogger(t),
		taskConfig: &drivers.TaskConfig{ID: "t"},
		procState:  drivers.TaskStateRunning,
		doneCh:     make(chan struct{}),
	}
	h.run()
	res := h.TaskStatus().ExitResult
	must.ErrorContains(t, res.Err, "shut down")
	must.Eq(t, drivers.ExitCodeUnknown, res.ExitCode)
	must.False(t, res.Successful())
}

// TestDriver_HandleWait_OOMKilled checks that the exit result a task runner
// waits for says whether the task was OOM killed: it is the result of the
// task events.
func TestDriver_HandleWait_OOMKilled(t *testing.T) {
	ci.Parallel(t)

	for _, killed := range []bool{true, false} {
		d := &Driver{ctx: context.Background()}
		h := &taskHandle{
			exec:   exitedExecutor{state: &executor.ProcessState{Pid: 42, ExitCode: 137, Signal: 9, Time: time.Now()}},
			logger: testlog.HCLogger(t),
		}
		h.oomKills = oomCount(killed)
		ch := make(chan *drivers.ExitResult, 1)
		d.handleWait(context.Background(), h, ch)
		res := <-ch
		must.Eq(t, 137, res.ExitCode)
		must.Eq(t, killed, res.OOMKilled)
	}
}

// waitingExecutor is an executor whose process exits when a test says so.
type waitingExecutor struct {
	executor.Executor
	exit chan *executor.ProcessState
}

func (e waitingExecutor) Wait(context.Context) (*executor.ProcessState, error) { return <-e.exit, nil }

// The status of a task is the same right after its start and after a restart of the client,
// and it stays as it was when the task ends.
func TestTaskHandle_TaskStatus(t *testing.T) {
	ci.Parallel(t)

	exit := make(chan *executor.ProcessState, 1)
	h := &taskHandle{ // as a start leaves it, before run
		exec:       waitingExecutor{exit: exit},
		logger:     testlog.HCLogger(t),
		taskConfig: &drivers.TaskConfig{ID: "t"},
		procState:  drivers.TaskStateRunning,
		doneCh:     make(chan struct{}),
	}
	before := h.TaskStatus()
	must.Eq(t, &drivers.ExitResult{}, before.ExitResult)

	exit <- &executor.ProcessState{Pid: 42, ExitCode: 137, Signal: 9, Time: time.Now()}
	h.run()
	must.Eq(t, &drivers.ExitResult{}, before.ExitResult)
	must.Eq(t, &drivers.ExitResult{ExitCode: 137, Signal: 9}, h.TaskStatus().ExitResult)
}
