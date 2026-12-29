// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// An executor that stands still, as one that waits for a disk, does not hold up the stop of
// its task: it is killed, and the task is stopped without it.
//
// Not parallel: it lowers shutdownTime.
func TestStopTask_ExecutorHangs(t *testing.T) {
	old := shutdownTime
	shutdownTime = time.Second
	t.Cleanup(func() { shutdownTime = old })

	for name, stop := range map[string]func(hclog.Logger, Executor, *plugin.Client, *drivers.TaskConfig, leftover.Trace) error{
		"stop": func(logger hclog.Logger, e Executor, client *plugin.Client, cfg *drivers.TaskConfig, trace leftover.Trace) error {
			return StopTask(logger, e, client, cfg, trace, "SIGTERM", 500*time.Millisecond)
		},
		"destroy": DestroyTask,
	} {
		t.Run(name, func(t *testing.T) {
			logger := testlog.HCLogger(t)
			cfg := &drivers.TaskConfig{ID: uuid.Generate(), AllocID: uuid.Generate(), Name: "web", AllocDir: t.TempDir()}
			dir := cfg.TaskDir().Dir
			must.NoError(t, os.MkdirAll(dir, 0o755))
			e, client, err := CreateExecutor(logger, nil, &ExecutorConfig{LogFile: filepath.Join(dir, "executor.out")})
			must.NoError(t, err)
			t.Cleanup(client.Kill)
			ps, err := e.Launch(&ExecCommand{Cmd: "/bin/sleep", Args: []string{"600"}, TaskDir: dir, Resources: &drivers.Resources{}})
			must.NoError(t, err)
			t.Cleanup(func() { _ = syscall.Kill(ps.Pid, syscall.SIGKILL) })
			executorPid := client.ReattachConfig().Pid
			trace := leftover.TraceOf(ps.Pid, executorPid)

			ci.Freeze(t, executorPid)
			t.Cleanup(func() { _ = syscall.Kill(executorPid, syscall.SIGCONT) }) // before client.Kill
			ended := make(chan error, 1)
			go func() { ended <- stop(logger, e, client, cfg, trace) }()
			select {
			case err := <-ended:
				must.NoError(t, err)
			case <-time.After(30 * time.Second):
				t.Fatal("the stop of the task waits for its executor")
			}
			must.True(t, client.Exited())
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return !isRunning(ps.Pid) }), wait.Timeout(5*time.Second)))
		})
	}
}

// isRunning is false for a process that has ended and waits for its parent.
func isRunning(pid int) bool {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	return err == nil && !strings.Contains(string(stat), ") Z ")
}
