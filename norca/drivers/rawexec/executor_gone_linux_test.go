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
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/opencontainers/cgroups"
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

// killExecutor kills the executor, and waits for its end.
func killExecutor(t *testing.T, executor int) {
	t.Helper()
	must.NoError(t, syscall.Kill(executor, syscall.SIGKILL))
	testutil.WaitForResult(func() (bool, error) { return syscall.Kill(executor, 0) != nil, nil },
		func(error) { t.Fatal("the executor still runs") })
}

// When the executor of a task is gone, the task runner destroys the task or finds it at the
// start of the client, and starts it again. The processes of the first run must not go on.
func TestRawExecDriver_ExecutorGone(t *testing.T) {
	ci.Parallel(t)
	ctestutil.ExecCompatible(t)
	for name, tc := range map[string]struct{ noCgroups, recover, ended bool }{
		"destroy":             {},
		"destroy, no cgroups": {noCgroups: true},
		"destroy, main ended": {ended: true},
		"recover":             {recover: true},
		"recover, main ended": {recover: true, ended: true},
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
			script, count := mark+" & "+mark+"; true", 3
			if tc.ended {
				script, count = mark+" & true", 1
			}
			must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{Command: "/bin/bash", Args: []string{"-c", script}}))
			t.Cleanup(h.MkAllocDir(task, false))
			handle, _, err := h.StartTask(task)
			must.NoError(t, err)
			t.Cleanup(func() { _ = h.DestroyTask(task.ID, true) })
			testutil.WaitForResult(func() (bool, error) { return len(processesOf(mark)) == count, nil },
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
			ch, err := h.WaitTask(context.Background(), task.ID)
			must.NoError(t, err)
			if tc.ended {
				must.NoError(t, (<-ch).Err)
			}
			killExecutor(t, state.ReattachConfig.Pid)
			if !tc.ended {
				must.Error(t, (<-ch).Err)
			}
			must.Len(t, count, processesOf(mark))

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

// The executor leaves the cgroup of its task before it kills it. When it cannot, the processes
// of the task end nevertheless.
func TestRawExecDriver_ExecutorCannotLeaveCgroup(t *testing.T) {
	ci.Parallel(t)
	ctestutil.CgroupsCompatibleV2(t)
	ctestutil.RequireCgroupsWritable(t)
	h := dtestutil.NewDriverHarness(t, newEnabledRawExecDriver(t))
	t.Cleanup(h.Kill)
	task := &drivers.TaskConfig{AllocID: uuid.Generate(), ID: uuid.Generate(), Name: "web"}

	// No cgroup can be made beside that of the task
	parent := filepath.Join(cgutil.CgroupRoot, "test-"+uuid.Short())
	cgroup := filepath.Join(parent, cgutil.CgroupScope(task.AllocID, task.Name))
	must.NoError(t, os.MkdirAll(cgroup, 0o755))
	t.Cleanup(func() { _ = cgroups.RemovePath(parent) })
	must.NoError(t, os.WriteFile(filepath.Join(parent, "cgroup.max.descendants"), []byte("1"), 0o644))
	task.Resources = &drivers.Resources{
		NomadResources: &structs.AllocatedTaskResources{},
		LinuxResources: &drivers.LinuxResources{CpusetCgroupPath: cgroup},
	}

	mark := fmt.Sprintf("sleep 86%d", time.Now().UnixNano()%1e6)
	must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{Command: "/bin/bash", Args: []string{"-c", mark + " & " + mark + "; true"}}))
	t.Cleanup(h.MkAllocDir(task, false))
	_, _, err := h.StartTask(task)
	must.NoError(t, err)
	t.Cleanup(func() { _ = h.DestroyTask(task.ID, true) })
	testutil.WaitForResult(func() (bool, error) { return len(processesOf(mark)) == 3, nil },
		func(error) { t.Fatal("the task does not run") })

	must.Error(t, h.StopTask(task.ID, time.Second, "SIGTERM"))
	must.NoError(t, h.DestroyTask(task.ID, true))
	must.SliceEmpty(t, processesOf(mark))
}
