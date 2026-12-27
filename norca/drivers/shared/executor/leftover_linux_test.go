// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// launchAndLose starts a task in an executor of its own, as a driver does, and returns what the
// client has saved before, and the processes of the task and of the executor.
func launchAndLose(t *testing.T, isolated bool) (start *drivers.TaskStart, task func() []int, executor int) {
	t.Helper()
	testutil.RequireCgroupsWritable(t)
	var test *testExecCmd
	if isolated {
		testutil.ExecCompatible(t)
		test = testExecutorCommandWithChroot(t)
	} else {
		test = testExecutorCommand(t)
	}
	command := test.command
	taskDir := command.TaskDir
	t.Cleanup(func() { _ = test.allocDir.Destroy() })
	start = &drivers.TaskStart{AllocID: filepath.Base(filepath.Dir(taskDir)), Name: filepath.Base(taskDir), TaskDir: taskDir}
	if cgutil.UseV2 {
		command.Env = append(command.Env, taskenv.CgroupParent+"=testing.scope")
		start.CgroupPath = command.Resources.LinuxResources.CpusetCgroupPath
		must.NoError(t, os.MkdirAll(start.CgroupPath, 0o755))
		t.Cleanup(func() {
			_ = os.WriteFile(filepath.Join(start.CgroupPath, "cgroup.kill"), []byte("1"), 0)
			_ = os.Remove(start.CgroupPath)
		})
	}

	exec, client, err := CreateExecutor(testlog.HCLogger(t), nil, &ExecutorConfig{
		LogFile: filepath.Join(taskDir, "executor.out"), LogLevel: "debug", FSIsolation: isolated,
	})
	must.NoError(t, err)
	t.Cleanup(client.Kill)
	mark := fmt.Sprintf("sleep 1000.%d", time.Now().UnixNano()) // finds the task among all processes
	command.Cmd = "/bin/bash"
	command.Args = []string{"-c", mark + " & " + mark + "; true"}
	command.StdoutPath, command.StderrPath = os.DevNull, os.DevNull
	command.ResourceLimits = isolated
	command.BasicProcessCgroup = !isolated
	command.ModePID, command.ModeIPC = "private", "private"
	_, err = exec.Launch(command)
	must.NoError(t, err)

	task = func() []int { return processesWith(t, mark) }
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(task()) == 3 }),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	return start, task, client.ReattachConfig().Pid
}

// processesWith returns the processes that run with the text in their command line.
func processesWith(t *testing.T, text string) []int {
	t.Helper()
	files, err := filepath.Glob("/proc/[0-9]*/cmdline")
	must.NoError(t, err)
	var pids []int
	for _, file := range files {
		line, _ := os.ReadFile(file) // empty when the process has ended
		if strings.Contains(strings.ReplaceAll(string(line), "\x00", " "), text) {
			var pid int
			_, err := fmt.Sscanf(file, "/proc/%d/cmdline", &pid)
			must.NoError(t, err)
			pids = append(pids, pid)
		}
	}
	return pids
}

func TestStopLeftover(t *testing.T) {
	ci.Parallel(t)
	for _, isolated := range []bool{false, true} {
		for _, executorGone := range []bool{false, true} {
			t.Run(fmt.Sprintf("isolated=%v executor gone=%v", isolated, executorGone), func(t *testing.T) {
				start, task, executor := launchAndLose(t, isolated)
				if executorGone && !cgutil.UseV2 && !isolated {
					must.NoError(t, syscall.Kill(executor, syscall.SIGKILL))
					start.StateLost = true
					must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
						return !slices.Contains(processesWith(t, start.TaskDir), executor)
					}), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
					_, err := StopLeftover(context.Background(), testlog.HCLogger(t), start, time.Second, "SIGTERM")
					must.ErrorIs(t, err, drivers.ErrLeftoverUnknown)
					for _, pid := range task() {
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
					return
				}
				other, otherTask, otherExecutor := launchAndLose(t, isolated)
				if executorGone {
					must.NoError(t, syscall.Kill(executor, syscall.SIGKILL))
					must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
						return !slices.Contains(processesWith(t, start.TaskDir), executor)
					}), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
				}

				found, err := StopLeftover(context.Background(), testlog.HCLogger(t), start, time.Second, "SIGTERM")
				must.NoError(t, err)
				must.True(t, found)
				must.SliceEmpty(t, task())
				must.False(t, slices.Contains(processesWith(t, start.TaskDir), executor))
				must.Len(t, 3, otherTask())
				must.True(t, slices.Contains(processesWith(t, other.TaskDir), otherExecutor))

				containers, err := os.ReadDir(filepath.Join(filepath.Dir(start.TaskDir), containerStateDir))
				if err == nil {
					must.SliceEmpty(t, containers)
				}
				if start.CgroupPath != "" {
					must.DirExists(t, start.CgroupPath)
				}

				found, err = StopLeftover(context.Background(), testlog.HCLogger(t), start, time.Second, "SIGTERM")
				must.NoError(t, err)
				must.False(t, found)
			})
		}
	}
}

// Without the state of the client nothing says whether the task had run. That there is no
// process left is an answer only where the client can look for one.
func TestStopLeftover_StateLost(t *testing.T) {
	ci.Parallel(t)
	dir := filepath.Join(t.TempDir(), uuid.Generate(), "web")
	must.NoError(t, os.MkdirAll(dir, 0o755))
	start := &drivers.TaskStart{AllocID: filepath.Base(filepath.Dir(dir)), Name: "web", TaskDir: dir, StateLost: true}
	stop := func() error {
		found, err := StopLeftover(context.Background(), testlog.HCLogger(t), start, time.Second, "")
		must.False(t, found)
		return err
	}
	must.ErrorIs(t, stop(), drivers.ErrLeftoverUnknown)

	if cgutil.UseV2 {
		// The machine was started again: the cgroup is not there
		start.CgroupPath = filepath.Join(cgutil.CgroupRoot, "testing.slice", cgutil.CgroupScope(start.AllocID, start.Name))
		must.NoError(t, stop())
	}
}
