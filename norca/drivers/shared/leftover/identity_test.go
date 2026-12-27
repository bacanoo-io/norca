// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package leftover

import (
	"os"
	"os/exec"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func TestProcess_Running(t *testing.T) {
	ci.Parallel(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcess$")
	cmd.Env = append(os.Environ(), processEnv+"=task")
	must.NoError(t, cmd.Start())
	p, err := Identify(cmd.Process.Pid)
	must.NoError(t, err)
	must.Eq(t, cmd.Process.Pid, p.PID)
	must.True(t, p.Running())

	// The same PID, but of a process that started at another time or before a restart
	later, reboot := p, p
	later.Started++
	reboot.Boot += "x"
	must.False(t, later.Running())
	must.False(t, reboot.Running())
	must.False(t, Process{}.Running())
	must.False(t, Process{PID: p.PID}.Running())

	must.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	must.False(t, p.Running())
}
