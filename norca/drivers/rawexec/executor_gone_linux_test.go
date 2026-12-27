// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package rawexec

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

	"github.com/bacanoo-io/norca/norca/ci"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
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

// When the executor of a task is gone, the task runner destroys the task or finds it at the
// start of the client, and starts it again. The processes of the first run must not go on.
func TestRawExecDriver_ExecutorGone(t *testing.T) {
	ci.Parallel(t)
	ctestutil.ExecCompatible(t)
	for name, tc := range map[string]struct{ noCgroups, recover bool }{
		"destroy":             {},
		"destroy, no cgroups": {noCgroups: true},
		"recover":             {recover: true},
		"recover, no cgroups": {recover: true, noCgroups: true},
	} {
		t.Run(name, func(t *testing.T) {
			newHarness := func() *dtestutil.DriverHarness {
				d := newEnabledRawExecDriver(t)
				d.config.NoCgroups = tc.noCgroups
				h := dtestutil.NewDriverHarness(t, d)
				t.Cleanup(h.Kill)
				return h
			}
			h := newHarness()
			mark := fmt.Sprintf("sleep 87%d", time.Now().UnixNano()%1e6)
			task := &drivers.TaskConfig{AllocID: uuid.Generate(), ID: uuid.Generate(), Name: "web"}
			must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{
				Command: "/bin/bash", Args: []string{"-c", mark + " & " + mark + "; true"},
			}))
			t.Cleanup(h.MkAllocDir(task, false))
			handle, _, err := h.StartTask(task)
			must.NoError(t, err)
			t.Cleanup(func() { _ = h.DestroyTask(task.ID, true) })
			testutil.WaitForResult(func() (bool, error) { return len(processesOf(mark)) == 3, nil },
				func(error) { t.Fatal("the task does not run") })
			other := newHarness()
			bystander := &drivers.TaskConfig{AllocID: task.AllocID, ID: uuid.Generate(), Name: "db"}
			must.NoError(t, bystander.EncodeConcreteDriverConfig(&TaskConfig{Command: "/bin/sleep", Args: []string{"600"}}))
			t.Cleanup(other.MkAllocDir(bystander, false))
			_, _, err = other.StartTask(bystander)
			must.NoError(t, err)
			t.Cleanup(func() { _ = other.DestroyTask(bystander.ID, true) })

			var state TaskState
			must.NoError(t, handle.GetDriverState(&state))
			killExecutor(t, state.Pid)
			ch, err := h.WaitTask(context.Background(), task.ID)
			must.NoError(t, err)
			must.Error(t, (<-ch).Err)
			must.Len(t, 3, processesOf(mark))

			if tc.recover {
				must.Error(t, newHarness().RecoverTask(handle))
			} else {
				must.NoError(t, h.DestroyTask(task.ID, true))
			}
			must.SliceEmpty(t, processesOf(mark))
			status, err := other.InspectTask(bystander.ID)
			must.NoError(t, err)
			must.Eq(t, drivers.TaskStateRunning, status.State)
		})
	}
}
