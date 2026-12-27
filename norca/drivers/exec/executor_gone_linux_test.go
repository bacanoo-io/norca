// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package exec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	ctestutils "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// processesOf returns the processes with the text in their command line.
func processesOf(text string) (pids []int) {
	files, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, file := range files {
		line, _ := os.ReadFile(file)
		if strings.Contains(strings.ReplaceAll(string(line), "\x00", " "), text) {
			pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(file)))
			pids = append(pids, pid)
		}
	}
	return pids
}

// killExecutor kills the executor of the task with the main process, and waits for its end.
func killExecutor(t *testing.T, main int) {
	t.Helper()
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", main))
	must.NoError(t, err)
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	executor, err := strconv.Atoi(fields[1])
	must.NoError(t, err)
	must.NoError(t, syscall.Kill(executor, syscall.SIGKILL))
	testutil.WaitForResult(func() (bool, error) { return syscall.Kill(executor, 0) != nil, nil },
		func(error) { t.Fatal("the executor still runs") })
}

// When the executor of a task is gone, the processes of the task must not go on beside its next
// run, which starts in the same directory.
func TestExecDriver_ExecutorGone(t *testing.T) {
	ctestutils.RequireCgroupsWritable(t)
	task := newTask(t, nil)
	mark := fmt.Sprintf("sleep 88%d", time.Now().UnixNano()%1e6)
	script := mark + " & " + mark + "; true"
	must.NoError(t, task.start(t, &TaskConfig{}, script))
	status, err := task.harness.InspectTask(task.ID)
	must.NoError(t, err)
	main, err := strconv.Atoi(status.DriverAttributes["pid"])
	must.NoError(t, err)
	testutil.WaitForResult(func() (bool, error) { return len(processesOf(mark)) == 3, nil },
		func(error) { t.Fatal("the task does not run") })

	killExecutor(t, main)
	ch, err := task.harness.WaitTask(context.Background(), task.ID)
	must.NoError(t, err)
	must.Error(t, (<-ch).Err)
	must.NoError(t, task.harness.DestroyTask(task.ID, true))
	must.SliceEmpty(t, processesOf(mark))

	task.ID += "-next"
	must.NoError(t, task.start(t, &TaskConfig{}, script))
	status, err = task.harness.InspectTask(task.ID)
	must.NoError(t, err)
	must.Eq(t, drivers.TaskStateRunning, status.State)
}
