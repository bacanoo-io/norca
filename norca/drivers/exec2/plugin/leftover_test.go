// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package plugin

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	ctests "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// A driver that does not know the task stops it by what was saved before the start.
func TestPlugin_StopLeftover(t *testing.T) {
	ci.Parallel(t)
	ctests.RequireRoot(t)
	allocID, name := uuid.Generate(), "leftover_"+uuid.Short()
	task := &drivers.TaskConfig{
		User: "norca:80000", ID: uuid.Generate(), Name: name, AllocID: allocID, Resources: basicResources(allocID, name),
	}
	must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{Command: "sleep", Args: []string{"infinity"}}))
	harness := newTestHarness(t, &Config{UnveilDefaults: true})
	defer harness.MkAllocDir(task, true)()
	_, _, err := harness.StartTask(task)
	must.NoError(t, err)
	defer func() { _ = harness.DestroyTask(task.ID, true) }()

	start := drivers.NewTaskStart(task)
	procs := filepath.Join(start.CgroupPath, "cgroup.procs")
	text, err := os.ReadFile(procs)
	must.NoError(t, err)
	must.NotEq(t, "", string(text))

	restarted := New(hclog.NewNullLogger()).(*Plugin)
	found, err := restarted.StopLeftover(context.Background(), start, 100*time.Millisecond, "")
	must.NoError(t, err)
	must.True(t, found)
	text, err = os.ReadFile(procs)
	must.NoError(t, err)
	must.Eq(t, "", string(text))

	found, err = restarted.StopLeftover(context.Background(), start, 100*time.Millisecond, "")
	must.NoError(t, err)
	must.False(t, found)

	// Without the state, the cgroup is what the driver knows the task by
	start.StateLost = true
	found, err = restarted.StopLeftover(context.Background(), start, 0, "")
	must.NoError(t, err)
	must.False(t, found)
	start.CgroupPath = ""
	_, err = restarted.StopLeftover(context.Background(), start, 0, "")
	must.ErrorIs(t, err, drivers.ErrLeftoverUnknown)
}

// A client that restarts knows a running task and how it ends, and no other process as the task.
func TestPlugin_RecoverTask(t *testing.T) {
	ci.Parallel(t)
	ctests.RequireRoot(t)
	allocID, name := uuid.Generate(), "recover_"+uuid.Short()
	config := &drivers.TaskConfig{
		User: "norca:80000", ID: uuid.Generate(), Name: name, AllocID: allocID, Resources: basicResources(allocID, name),
	}
	must.NoError(t, config.EncodeConcreteDriverConfig(&TaskConfig{Command: "sh", Args: []string{"-c", "sleep 2; exit 5"}}))
	harness := newTestHarness(t, &Config{UnveilDefaults: true})
	defer harness.MkAllocDir(config, true)()
	handle, _, err := harness.StartTask(config)
	must.NoError(t, err)
	defer func() { _ = harness.DestroyTask(config.ID, true) }()

	wait := func(p *Plugin) *drivers.ExitResult {
		t.Helper()
		ch, err := p.WaitTask(context.Background(), config.ID)
		must.NoError(t, err)
		select {
		case result := <-ch:
			return result
		case <-time.After(10 * time.Second):
			t.Fatal("the task does not end")
			return nil
		}
	}
	var log bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &log, Level: hclog.Warn})
	running := New(logger).(*Plugin)
	must.NoError(t, running.RecoverTask(handle))
	must.Eq(t, "", log.String())

	limit := filepath.Join(config.Resources.LinuxResources.CpusetCgroupPath, "memory.max")
	must.NoError(t, os.WriteFile(limit, []byte("max"), 0o644))
	must.NoError(t, New(logger).(*Plugin).RecoverTask(handle))
	must.StrContains(t, log.String(), "lost its memory limit")
	status, err := running.InspectTask(config.ID)
	must.NoError(t, err)
	must.Eq(t, drivers.TaskStateRunning, status.State)
	must.Eq(t, &drivers.ExitResult{ExitCode: 5}, wait(running))
	must.Eq(t, &drivers.ExitResult{ExitCode: 5}, wait(running), must.Sprint("each who waits is told"))

	ended := New(hclog.NewNullLogger()).(*Plugin)
	must.NoError(t, ended.RecoverTask(handle))
	must.Eq(t, &drivers.ExitResult{ExitCode: 5}, wait(ended))
	must.NoError(t, ended.StopTask(config.ID, time.Second, "SIGTERM"))
	must.NoError(t, ended.DestroyTask(config.ID, true))
}
