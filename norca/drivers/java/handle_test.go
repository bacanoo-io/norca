// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package java

import (
	"context"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/shared/executor"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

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
	}
	before := h.TaskStatus()
	must.Eq(t, &drivers.ExitResult{}, before.ExitResult)

	exit <- &executor.ProcessState{Pid: 42, ExitCode: 137, Signal: 9, Time: time.Now()}
	h.run()
	must.Eq(t, &drivers.ExitResult{}, before.ExitResult)
	must.Eq(t, &drivers.ExitResult{ExitCode: 137, Signal: 9}, h.TaskStatus().ExitResult)
}
