// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package process

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/shoenig/test/must"
)

func TestSignals_Send_error(t *testing.T) {
	for _, pid := range []int{-1, 0, 1} {
		t.Run(fmt.Sprintf("pid(%d)", pid), func(t *testing.T) {
			err := Signals(leftover.Process{PID: pid}).Send(syscall.SIGTERM)
			must.EqError(t, err, fmt.Sprintf("not a valid PID to signal: %d", pid))
		})
	}
}

// startSleep starts a process that leads its group, as each service of a host does.
func startSleep(t *testing.T, seconds string) (*exec.Cmd, leftover.Process) {
	t.Helper()
	cmd := exec.Command("sleep", seconds)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	must.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	p, err := leftover.Identify(cmd.Process.Pid)
	must.NoError(t, err)
	return cmd, p
}

// The PID of a task that has ended may be that of another process.
func TestSignals_Send(t *testing.T) {
	cmd, p := startSleep(t, "60")

	other := p
	other.Started--
	must.ErrorIs(t, Signals(other).Send(syscall.SIGKILL), os.ErrProcessDone)
	must.True(t, p.Running())

	must.NoError(t, Signals(p).Send(syscall.SIGTERM))
	_ = cmd.Wait()
	must.Eq(t, syscall.SIGTERM, cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
	must.ErrorIs(t, Signals(p).Send(syscall.SIGTERM), os.ErrProcessDone)
}
