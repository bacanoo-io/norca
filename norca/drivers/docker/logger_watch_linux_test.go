// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/drivers/docker/docklog"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// countingTask writes one number after the other until the file end is in its directory.
func countingTask(t *testing.T) *drivers.TaskConfig {
	task, _, _ := dockerTask(t)
	cfg := newTaskConfig("", []string{"sh", "-c",
		`i=0; while [ ! -e "$NORCA_TASK_DIR/end" ]; do echo $i; i=$((i+1)); sleep 0.05; done; echo last $i`})
	must.NoError(t, task.EncodeConcreteDriverConfig(&cfg))
	return task
}

func collected(t *testing.T, task *drivers.TaskConfig) string {
	log, err := os.ReadFile(filepath.Join(task.TaskDir().LogDir, task.Name+".stdout.0"))
	must.NoError(t, err)
	return string(log)
}

func waitUntil(t *testing.T, what string, f func() bool) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(f), wait.Timeout(30*time.Second), wait.Gap(20*time.Millisecond)),
		must.Sprint(what))
}

// loggersOf returns the IDs of the processes that collect the output of the task.
func loggersOf(t *testing.T, task *drivers.TaskConfig) (pids []int) {
	t.Helper()
	dirs, err := filepath.Glob("/proc/[0-9]*/cmdline")
	must.NoError(t, err)
	for _, path := range dirs {
		line, err := os.ReadFile(path)
		args := strings.Split(strings.TrimSuffix(string(line), "\x00"), "\x00")
		if err != nil || len(args) != 3 || args[1] != docklog.PluginName || args[2] != containerName(task.Name, task.AllocID) {
			continue
		}
		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(path)))
		must.NoError(t, err)
		pids = append(pids, pid)
	}
	return pids
}

// mustHaveAll ends the task, and checks that each of its lines is in the log.
func mustHaveAll(t *testing.T, task *drivers.TaskConfig, handle *taskHandle) {
	t.Helper()
	must.NoError(t, os.WriteFile(filepath.Join(task.TaskDir().LocalDir, "end"), nil, 0o600))
	select {
	case <-handle.waitCh:
	case <-time.After(30 * time.Second):
		t.Fatal("the task did not end")
	}
	waitUntil(t, "no last line", func() bool { return strings.Contains(collected(t, task), "last ") })
	lines := map[string]bool{}
	for _, line := range strings.Split(collected(t, task), "\n") {
		lines[line] = true
	}
	for i := 0; ; i++ {
		if lines[fmt.Sprintf("last %d", i)] {
			must.Greater(t, 10, i)
			return
		}
		must.True(t, lines[strconv.Itoa(i)], must.Sprintf("line %d is missing", i))
	}
}

// The process that collects the output of a container ends while the container runs.
// Another one takes its place, and no line is lost.
func TestDockerDriver_LoggerEnds(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	task := countingTask(t)
	_, driver, handle, cleanup := dockerSetup(t, task, nil)
	defer cleanup()
	must.NoError(t, driver.WaitUntilStarted(task.ID, 5*time.Second))
	waitUntil(t, "no output", func() bool { return strings.Count(collected(t, task), "\n") > 5 })

	for range 2 {
		pids := loggersOf(t, task)
		must.Len(t, 1, pids)
		must.NoError(t, syscall.Kill(pids[0], syscall.SIGKILL))
		waitUntil(t, "no new docker logger", func() bool {
			now := loggersOf(t, task)
			return len(now) == 1 && now[0] != pids[0]
		})
		size := len(collected(t, task))
		waitUntil(t, "no output after the new docker logger", func() bool { return len(collected(t, task)) > size })
	}
	mustHaveAll(t, task, handle)
	waitUntil(t, "a docker logger goes on", func() bool { return len(loggersOf(t, task)) == 0 })
}

// The driver could not record the last docker logger. The next client knows only the one
// before, which has ended: it ends the last one too, as two of them write each line twice.
func TestDockerDriver_RecoverTask_UnknownLogger(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	task := countingTask(t)
	_, _, handle, cleanup := dockerSetup(t, task, nil)
	defer cleanup()
	waitUntil(t, "no output", func() bool { return strings.Count(collected(t, task), "\n") > 5 })

	// The first client is gone, with its watch
	handle.loggerWatch.cancel()
	<-handle.loggerWatch.done
	old := handle.buildState()
	unknown := handle.dloggerPluginClient
	old.ReattachConfig.Pid = endedProcess(t)

	next := dockerDriverHarness(t, nil).Impl().(*Driver)
	state := drivers.NewTaskHandle(taskHandleVersion)
	state.Config = task
	must.NoError(t, state.SetDriverState(old))
	must.NoError(t, next.RecoverTask(state))
	recovered, ok := next.tasks.Get(task.ID)
	must.True(t, ok)
	waitUntil(t, "the unknown docker logger goes on", unknown.Exited)
	must.Len(t, 1, loggersOf(t, task))
	handle.loggerWatch.canRestart = false // the first client starts no last one
	mustHaveAll(t, task, recovered)
}

// endedProcess returns the ID of a process that has ended.
func endedProcess(t *testing.T) int {
	_, client, err := docklog.LaunchDockerLogger(testlog.HCLogger(t), "ended")
	must.NoError(t, err)
	defer client.Kill()
	return client.ReattachConfig().Pid
}
