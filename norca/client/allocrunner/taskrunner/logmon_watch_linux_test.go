// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/logmon"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// storedLogmon is the ID of the logmon process in the stored state of the task.
func storedLogmon(t *testing.T, tr *TaskRunner) int {
	t.Helper()
	hook := tr.hookState("logmon")
	must.NotNil(t, hook)
	var reattach struct{ Pid int }
	must.NoError(t, json.Unmarshal([]byte(hook.Data[logmonReattachKey]), &reattach))
	must.Positive(t, reattach.Pid)
	return reattach.Pid
}

func waitUntil(t *testing.T, what string, f func() bool) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(f), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)),
		must.Sprint(what))
}

// The process that collects the output of a task ends while the task runs. Another
// one takes its place: the task goes on, and what it writes meanwhile is not lost.
func TestTaskRunner_LogmonEnds(t *testing.T) {
	ci.Parallel(t)
	ctestutil.ExecCompatible(t) // raw_exec with its cgroup

	alloc := mock.BatchAlloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Driver = "raw_exec"
	task.Config = map[string]any{
		"command": "/bin/bash",
		// Without a pause: the pipe is full while nobody reads
		"args": []string{"-c", `i=0; while [ ! -e "$NORCA_TASK_DIR/end" ]; do echo $i; i=$((i+1)); sleep 0.001; done; echo last $i`},
	}
	tr, _, cleanup := runTestTaskRunner(t, alloc, task.Name)
	defer cleanup()
	testWaitForTaskToStart(t, tr)

	output := func() string {
		log, err := os.ReadFile(filepath.Join(tr.taskDir.LogDir, task.Name+".stdout.0"))
		must.NoError(t, err)
		return string(log)
	}
	waitUntil(t, "no output", func() bool { return strings.Count(output(), "\n") > 20 })

	for range 2 {
		pid := storedLogmon(t, tr)
		must.NoError(t, syscall.Kill(pid, syscall.SIGKILL))
		waitUntil(t, "no new logmon", func() bool { return storedLogmon(t, tr) != pid })
		size := len(output())
		waitUntil(t, "no output after the new logmon", func() bool { return len(output()) > size })
	}

	must.NoError(t, os.WriteFile(filepath.Join(tr.taskDir.LocalDir, "end"), nil, 0o600))
	testWaitForTaskToDie(t, tr)
	state := tr.TaskState()
	must.False(t, state.Failed, must.Sprintf("%v", state.Events))
	must.Zero(t, state.Restarts)
	var told int
	for _, event := range state.Events {
		if event.Type == structs.TaskHookMessage && strings.Contains(event.Message, "collects the output") {
			told++
		}
	}
	must.One(t, told) // for the two in a row

	// Each end may cost what the ended process had not written yet: 100 ms of output,
	// or a part of a line. The lines are in their order.
	waitUntil(t, "no last line", func() bool { return strings.Contains(output(), "last ") })
	var gaps, before int
	for _, line := range strings.Fields(output()[:strings.Index(output(), "last ")]) {
		n, err := strconv.Atoi(line)
		if err != nil || n < before {
			gaps++
			continue
		}
		if n > before+1 {
			gaps++
		}
		before = n
	}
	must.LessEq(t, 4, gaps, must.Sprint("lines are missing or not in order"))
}

// A client that ended after it started a new logmon and before it stored it leaves
// one behind that nobody knows. The next client ends it: two of them would share
// the lines.
func TestTaskRunner_LogmonHook_UnknownOne(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.BatchAlloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	dir := t.TempDir()
	runner := &TaskRunner{taskName: task.Name, logmonHookConfig: newLogMonHookConfig(task.Name, task.LogConfig, dir)}

	first := newLogMonHook(runner, testlog.HCLogger(t))
	req := interfaces.TaskPrestartRequest{Task: task}
	var resp interfaces.TaskPrestartResponse
	must.NoError(t, first.Prestart(context.Background(), &req, &resp))
	first.logmonPluginClient.Kill()

	_, unknown, err := logmon.LaunchLogMon(testlog.HCLogger(t), dir, task.Name, nil)
	must.NoError(t, err)
	defer unknown.Kill()

	second := newLogMonHook(runner, testlog.HCLogger(t))
	req.PreviousState = resp.State
	must.NoError(t, second.Prestart(context.Background(), &req, &resp))
	defer func() { _ = second.Stop(context.Background(), nil, nil) }()
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		if !unknown.Exited() {
			return fmt.Errorf("process %s goes on", unknown.ID())
		}
		return nil
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))
	must.False(t, second.logmonPluginClient.Exited())
}
