// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package leftover

import (
	"os"
	"os/exec"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// The main process is only known when it is a child of the executor: else the PID is of a
// process that has nothing to do with the task and must not be stopped.
func TestTraceOf(t *testing.T) {
	ci.Parallel(t)
	cmd := exec.Command("sleep", "60")
	must.NoError(t, cmd.Start())
	pid := cmd.Process.Pid

	trace := TraceOf(pid, os.Getpid())
	must.Eq(t, pid, trace.Main.PID)
	must.True(t, trace.Main.Running())
	must.Eq(t, "", trace.Cgroup, must.Sprint("this program made no cgroup for itself"))
	must.Eq(t, Trace{}, TraceOf(pid, os.Getppid()))

	must.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	must.False(t, trace.Main.Running())
	must.Eq(t, Trace{}, TraceOf(pid, os.Getpid()))
}
