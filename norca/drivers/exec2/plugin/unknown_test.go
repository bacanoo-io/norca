// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package plugin

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/resources/process"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/task"
	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// The client tells a task that is gone from one that works by this error.
func TestPlugin_UnknownTask(t *testing.T) {
	ci.Parallel(t)
	p := New(testlog.HCLogger(t)).(*Plugin)
	_, err := p.WaitTask(context.Background(), "x")
	must.ErrorIs(t, err, drivers.ErrTaskNotFound)
	_, err = p.InspectTask("x")
	must.ErrorIs(t, err, drivers.ErrTaskNotFound)
	_, err = p.TaskStats(context.Background(), "x", time.Second)
	must.ErrorIs(t, err, drivers.ErrTaskNotFound)
	must.ErrorIs(t, p.StopTask("x", time.Second, ""), drivers.ErrTaskNotFound)
	must.ErrorIs(t, p.DestroyTask("x", true), drivers.ErrTaskNotFound)
	must.ErrorIs(t, p.SignalTask("x", "SIGHUP"), drivers.ErrTaskNotFound)
}

func TestParseSignal(t *testing.T) {
	ci.Parallel(t)
	for name, exp := range map[string]syscall.Signal{
		"SIGWINCH": syscall.SIGWINCH, "sigterm": syscall.SIGTERM, "SIGUSR1": syscall.SIGUSR1,
	} {
		sig, err := parseSignal(name)
		must.NoError(t, err)
		must.Eq(t, exp, sig)
	}
	for _, name := range []string{"", "SIGNOTHING", "9"} {
		_, err := parseSignal(name)
		must.Error(t, err)
	}
}

// A task of before a restart of the machine is not recovered: the client starts it again.
func TestPlugin_RecoverTask_Gone(t *testing.T) {
	ci.Parallel(t)
	p := New(testlog.HCLogger(t)).(*Plugin)
	config := &drivers.TaskConfig{
		ID: "id", Name: "web", AllocDir: filepath.Join(t.TempDir(), "a1"),
		Resources: &drivers.Resources{LinuxResources: &drivers.LinuxResources{}},
	}
	handle := drivers.NewTaskHandle(handleVersion)
	handle.Config = config
	must.NoError(t, handle.SetDriverState(&task.State{
		TaskConfig: config, Process: leftover.Process{PID: syscall.Getpid(), Started: 1, Boot: "x"},
	}))
	must.ErrorIs(t, p.RecoverTask(handle), process.ErrGone)
	_, err := p.InspectTask("id")
	must.ErrorIs(t, err, drivers.ErrTaskNotFound)
}
