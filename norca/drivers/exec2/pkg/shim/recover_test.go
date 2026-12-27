// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package shim

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/resources/process"
	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/shoenig/test/must"
)

// startProcess starts a process that leads its group and stands for a task.
func startProcess(t *testing.T, seconds string) (*exec.Cmd, leftover.Process) {
	t.Helper()
	cmd := exec.Command("sleep", seconds)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	must.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	p, err := leftover.Identify(cmd.Process.Pid)
	must.NoError(t, err)
	return cmd, p
}

func recoverEnv(t *testing.T) *Environment {
	dir := filepath.Join(t.TempDir(), "web")
	must.NoError(t, os.MkdirAll(filepath.Join(dir, "private"), 0o755))
	return &Environment{TaskDir: dir, StatusFile: filepath.Join(dir, "private", "status"), Cgroup: fakeCgroup(t)}
}

// After a restart of the machine the PID of a task can be that of another process.
func TestRecover_OtherProcess(t *testing.T) {
	_, p := startProcess(t, "60")
	p.Boot = "another run of the system"
	_, err := Recover(p, recoverEnv(t))
	must.ErrorIs(t, err, process.ErrGone)
}

func TestRecover_Stop(t *testing.T) {
	cmd, p := startProcess(t, "60")
	e, err := Recover(p, recoverEnv(t))
	must.NoError(t, err)
	must.Eq(t, p, e.Process())

	// The cgroup of the test cannot be read, so the process group is killed
	must.NoError(t, e.Stop(syscall.SIGCONT, time.Second))
	_ = cmd.Wait()
	must.Eq(t, syscall.SIGKILL, cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
	result := <-e.WaitCh()
	must.ErrorIs(t, result.Err, process.ErrGone)
	must.NoError(t, e.Stop(syscall.SIGTERM, time.Second), must.Sprint("the task has ended"))
	must.NoError(t, e.Kill())
}
