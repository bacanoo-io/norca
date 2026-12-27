// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package task

import (
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/resources"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/resources/process"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/shim"
	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

type testRunner struct {
	shim.ExecTwo
	result chan *drivers.ExitResult
}

func (r testRunner) Process() leftover.Process     { return leftover.Process{PID: 7} }
func (r testRunner) WaitCh() process.WaitCh        { return r.result }
func (r testRunner) Stats() *resources.Utilization { return &resources.Utilization{} }

func TestHandle_Done(t *testing.T) {
	for state, exp := range map[drivers.TaskState]*drivers.ExitResult{
		drivers.TaskStateExited:  {ExitCode: 3},
		drivers.TaskStateUnknown: {ExitCode: -1, Err: errors.New("x")},
	} {
		runner := testRunner{result: make(chan *drivers.ExitResult, 1)}
		started := time.Now().Add(-time.Hour)
		h := NewHandle(runner, &drivers.TaskConfig{ID: "id"}, started)
		must.True(t, h.IsRunning())
		must.Nil(t, h.Status().ExitResult)
		select {
		case <-h.Done():
			t.Fatal("the task runs")
		default:
		}

		runner.result <- exp
		for range 3 { // each who waits is told
			<-h.Done()
		}
		must.False(t, h.IsRunning())
		status := h.Status()
		must.Eq(t, state, status.State)
		must.Eq(t, exp.ExitCode, status.ExitResult.ExitCode)
		must.Eq(t, started, status.StartedAt)
		must.False(t, status.CompletedAt.IsZero())
		must.Eq(t, "7", status.DriverAttributes["pid"])
	}
}

// Several readers may ask for the statistics at once.
func TestHandle_Stats(t *testing.T) {
	h := NewHandle(testRunner{result: make(chan *drivers.ExitResult, 1)}, &drivers.TaskConfig{}, time.Now())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Stats()
	}()
	must.NotNil(t, h.Stats())
	<-done
}
