// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package executor

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
)

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	must.NoError(t, err)
	return fi.Mode()
}

// The command of a task is made executable where the task brings it, and not a file
// of the host that a link leads to.
func TestUniversalExecutor_MakeExecutable_Links(t *testing.T) {
	ci.Parallel(t)
	host := t.TempDir()
	plain := filepath.Join(host, "plain")
	must.NoError(t, os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o600))
	tool := filepath.Join(host, "tool")
	must.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755))

	launch := func(t *testing.T, prepare func(local string)) error {
		testExecCmd := testExecutorCommand(t)
		defer testExecCmd.allocDir.Destroy()
		cmd := testExecCmd.command
		cmd.Resources.LinuxResources.CpusetCgroupPath = ""
		cmd.Cmd = "bin/run"
		must.NoError(t, os.Mkdir(filepath.Join(cmd.TaskDir, "local", "bin"), 0o755))
		prepare(filepath.Join(cmd.TaskDir, "local"))
		executor := NewExecutor(testlog.HCLogger(t), 0)
		defer executor.Shutdown("SIGKILL", 0)
		_, err := executor.Launch(cmd)
		return err
	}

	t.Run("link to a host file", func(t *testing.T) {
		err := launch(t, func(local string) {
			must.NoError(t, os.Symlink(plain, filepath.Join(local, "bin", "run")))
		})
		must.ErrorContains(t, err, "executable")
		must.Eq(t, 0o600, fileMode(t, plain))
	})
	t.Run("link to a host directory", func(t *testing.T) {
		err := launch(t, func(local string) {
			must.NoError(t, os.Remove(filepath.Join(local, "bin")))
			must.NoError(t, os.Symlink(host, filepath.Join(local, "bin")))
			must.NoError(t, os.Rename(plain, filepath.Join(host, "run")))
		})
		must.NoError(t, os.Rename(filepath.Join(host, "run"), plain))
		must.ErrorContains(t, err, "executable")
		must.Eq(t, 0o600, fileMode(t, plain))
	})
	t.Run("hard link to a host file", func(t *testing.T) {
		err := launch(t, func(local string) {
			if err := os.Link(plain, filepath.Join(local, "bin", "run")); err != nil {
				t.Skipf("no hard link here: %v", err)
			}
		})
		must.ErrorContains(t, err, "executable")
		must.Eq(t, 0o600, fileMode(t, plain))
	})
	t.Run("link to an executable of the host", func(t *testing.T) {
		must.NoError(t, launch(t, func(local string) {
			must.NoError(t, os.Symlink(tool, filepath.Join(local, "bin", "run")))
		}))
	})
	t.Run("link inside", func(t *testing.T) {
		must.NoError(t, launch(t, func(local string) {
			real := filepath.Join(local, "run-1.0")
			must.NoError(t, os.WriteFile(real, []byte("#!/bin/sh\n"), 0o600))
			must.NoError(t, os.Symlink("../run-1.0", filepath.Join(local, "bin", "run")))
		}))
	})
}

// The log file of the executor is in the directory of the task.
func TestExecutorCmd_LogFile_Links(t *testing.T) {
	ci.Parallel(t)
	bin, err := os.Executable()
	must.NoError(t, err)
	host := filepath.Join(t.TempDir(), "file")
	must.NoError(t, os.WriteFile(host, []byte("host"), 0o600))
	taskDir := filepath.Join(t.TempDir(), "web")
	must.NoError(t, os.Mkdir(taskDir, 0o777))
	logFile := filepath.Join(taskDir, "executor.out")
	must.NoError(t, os.Symlink(host, logFile))

	cfg, err := json.Marshal(&ExecutorConfig{LogFile: logFile, LogLevel: "debug"})
	must.NoError(t, err)
	// It ends without the handshake cookie of a plugin, after it opened the log.
	out, err := exec.Command(bin, "executor", string(cfg)).CombinedOutput()
	must.Error(t, err)
	must.StrContains(t, string(out), "failed to open the executor log file")
	b, err := os.ReadFile(host)
	must.NoError(t, err)
	must.Eq(t, "host", string(b))
}
