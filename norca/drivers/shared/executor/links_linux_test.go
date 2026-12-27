// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// The state of the container is not kept where a task can write.
func TestExecutor_Isolation_StateDir(t *testing.T) {
	ci.Parallel(t)
	must.Error(t, structs.CheckTaskDirName(containerStateDir))
	testutil.ExecCompatible(t)
	host := t.TempDir()
	testExecCmd := testExecutorCommandWithChroot(t)
	execCmd, allocDir := testExecCmd.command, testExecCmd.allocDir
	defer allocDir.Destroy()
	execCmd.Cmd = "/bin/echo"
	execCmd.ResourceLimits = true // as the drivers do: a cgroup of its own
	must.NoError(t, os.Symlink(host, filepath.Join(allocDir.SharedDir, "container")))

	executor := NewExecutorWithIsolation(testlog.HCLogger(t), 0)
	defer executor.Shutdown("SIGKILL", 0)
	_, err := executor.Launch(execCmd)
	must.NoError(t, err)
	_, err = executor.Wait(context.Background())
	must.NoError(t, err)

	entries, err := os.ReadDir(host)
	must.NoError(t, err)
	must.Len(t, 0, entries)
	fi, err := os.Lstat(filepath.Join(allocDir.AllocDir, containerStateDir))
	must.NoError(t, err)
	must.Eq(t, os.ModeDir|0o700, fi.Mode())
}

// The command of a task can be a file of the host. One that is not executable there is not
// made so.
func TestExecutor_Isolation_MakeExecutable_Chroot(t *testing.T) {
	ci.Parallel(t)
	testutil.ExecCompatible(t)
	host := t.TempDir()
	script := filepath.Join(host, "script")
	must.NoError(t, os.WriteFile(script, []byte("#!/bin/bash\nexit 7\n"), 0o600))
	must.NoError(t, os.Symlink("script", filepath.Join(host, "link")))

	for _, name := range []string{"script", "link"} {
		testExecCmd := testExecutorCommandWithChroot(t)
		execCmd, allocDir := testExecCmd.command, testExecCmd.allocDir
		defer allocDir.Destroy()
		execCmd.Mounts = append(execCmd.Mounts, &drivers.MountConfig{TaskPath: host, HostPath: host, Readonly: true, Chroot: true})
		execCmd.Cmd = filepath.Join(host, name)
		execCmd.ResourceLimits = true // as the drivers do: a cgroup of its own

		executor := NewExecutorWithIsolation(testlog.HCLogger(t), 0)
		defer executor.Shutdown("SIGKILL", 0)
		_, err := executor.Launch(execCmd)
		must.Error(t, err)
		must.Eq(t, 0o600, fileMode(t, script))
	}
}
