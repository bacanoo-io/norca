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

// A file of the chroot is a hard link of the host file. When the command of the task
// is not executable, the one on the host stays as it is.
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
		must.NoError(t, allocDir.NewTaskDir("web").Build(true, map[string]string{host: host}))
		execCmd.Cmd = filepath.Join(host, name)

		executor := NewExecutorWithIsolation(testlog.HCLogger(t), 0)
		defer executor.Shutdown("SIGKILL", 0)
		_, err := executor.Launch(execCmd)
		must.NoError(t, err)
		state, err := executor.Wait(context.Background())
		must.NoError(t, err)
		testExecCmd.command.Close()
		testExecCmd.outputCopyDone.Wait()
		must.Eq(t, 7, state.ExitCode, must.Sprintf("%s: %s%s", name, testExecCmd.stdout, testExecCmd.stderr))
		must.Eq(t, 0o600, fileMode(t, script))
	}
}

// The directory of the allocations may itself be reached through a link of the
// operator.
func TestCopyChrootFile_LinkedAllocDir(t *testing.T) {
	ci.Parallel(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	must.NoError(t, err)
	host := filepath.Join(root, "script")
	must.NoError(t, os.WriteFile(host, []byte("#!/bin/bash\n"), 0o600))
	must.NoError(t, os.Mkdir(filepath.Join(root, "data"), 0o755))
	must.NoError(t, os.Symlink("data", filepath.Join(root, "alloc_dir")))

	taskDir := filepath.Join(root, "alloc_dir", "alloc", "web")
	path := filepath.Join(taskDir, host)
	must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must.NoError(t, os.Link(host, path))

	must.NoError(t, copyChrootFile(taskDir, path))
	must.Eq(t, 0o755, fileMode(t, path))
	must.Eq(t, 0o600, fileMode(t, host))
}
