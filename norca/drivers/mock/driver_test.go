// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mock

import (
	"context"
	"io"
	"os"
	"runtime"
	"testing"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/lib/fifo"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/testtask"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	basePlug "github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
)

func TestMockDriver_StartWaitRecoverWaitStop(t *testing.T) {
	ci.Parallel(t)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	logger := testlog.HCLogger(t)
	d := NewMockDriver(ctx, logger).(*Driver)
	harness := dtestutil.NewDriverHarness(t, d)
	defer harness.Kill()

	var data []byte
	must.NoError(t, basePlug.MsgPackEncode(&data, &Config{}))
	bconfig := &basePlug.Config{PluginConfig: data}
	must.NoError(t, harness.SetConfig(bconfig))

	task := &drivers.TaskConfig{
		AllocID: uuid.Generate(),
		ID:      uuid.Generate(),
		Name:    "sleep",
		Env:     map[string]string{},
	}
	tc := &TaskConfig{
		Command: Command{
			RunFor:         "10s",
			runForDuration: time.Second * 10,
		},
		PluginExitAfter:         "30s",
		pluginExitAfterDuration: time.Second * 30,
	}
	must.NoError(t, task.EncodeConcreteDriverConfig(&tc))

	testtask.SetTaskConfigEnv(task)
	cleanup := mkTestAllocDir(t, harness, logger, task)
	t.Cleanup(cleanup)

	handle, _, err := harness.StartTask(task)
	must.NoError(t, err)

	originalStatus, err := d.InspectTask(task.ID)
	must.NoError(t, err)

	// The question goes to the driver in the background, so the task is taken away before it
	d.tasks.Delete(task.ID)
	ch, err := harness.WaitTask(context.Background(), task.ID)
	must.NoError(t, err)
	must.Error(t, exitResult(t, ch).Err)
	_, err = d.InspectTask(task.ID)
	must.Eq(t, drivers.ErrTaskNotFound, err)

	err = d.RecoverTask(handle)
	must.NoError(t, err)

	// need to make sure the task is left running and doesn't just immediately
	// exit after we recover it
	must.Wait(t, wait.ContinualSuccess(
		wait.BoolFunc(func() bool {
			status, err := d.InspectTask(task.ID)
			must.NoError(t, err)
			return status.State == "running"
		}),
		wait.Timeout(1*time.Second),
		wait.Gap(100*time.Millisecond),
	))

	status, err := d.InspectTask(task.ID)
	must.NoError(t, err)
	must.Eq(t, originalStatus, status)

	ch, err = harness.WaitTask(context.Background(), task.ID)
	must.NoError(t, err)

	time.Sleep(300 * time.Millisecond)
	must.NoError(t, d.StopTask(task.ID, 0, "SIGKILL"))
	result := exitResult(t, ch)
	must.NoError(t, result.Err)
	must.Zero(t, result.ExitCode)
	must.NoError(t, d.DestroyTask(task.ID, false))
}

// exitResult returns the answer to a WaitTask.
func exitResult(t *testing.T, ch <-chan *drivers.ExitResult) *drivers.ExitResult {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(30 * time.Second):
		t.Fatal("no answer of the driver")
		return nil
	}
}

// A task with kill_after goes on for that time when it is stopped, also after the client has
// restarted.
func TestMockDriver_KillAfter(t *testing.T) {
	ci.Parallel(t)
	const killAfter = 300 * time.Millisecond
	for _, tc := range []struct {
		name      string
		config    TaskConfig
		recovered bool
		least     time.Duration
	}{
		{name: "goes on", config: TaskConfig{Command: Command{RunFor: "1h"}, KillAfter: killAfter.String()}, least: killAfter},
		{name: "recovered", config: TaskConfig{Command: Command{RunFor: "1h"}, KillAfter: killAfter.String()}, recovered: true, least: killAfter},
		{name: "ends before", config: TaskConfig{Command: Command{RunFor: "100ms"}, KillAfter: "1h"}},
		{name: "none", config: TaskConfig{Command: Command{RunFor: "1h"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			d := NewMockDriver(t.Context(), testlog.HCLogger(t)).(*Driver)
			task := &drivers.TaskConfig{ID: "web", Name: "web"}
			task.StdoutPath, task.StderrPath = discard(t), discard(t)
			must.NoError(t, task.EncodeConcreteDriverConfig(&tc.config))
			handle, _, err := d.StartTask(task)
			must.NoError(t, err)
			if tc.recovered {
				first, _ := d.tasks.Get(task.ID)
				defer first.kill()
				d.tasks.Delete(task.ID)
				handle = handle.Copy()
				handle.Config.StdoutPath, handle.Config.StderrPath = discard(t), discard(t)
				must.NoError(t, d.RecoverTask(handle))
			}

			ended, err := d.WaitTask(t.Context(), task.ID)
			must.NoError(t, err)
			stop := time.Now()
			must.NoError(t, d.StopTask(task.ID, 0, ""))
			must.NoError(t, exitResult(t, ended).Err)
			must.GreaterEq(t, tc.least, time.Since(stop))
		})
	}
}

// discard returns the path of a log that nobody keeps.
func discard(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return os.DevNull
	}
	path := "//./pipe/" + uuid.Generate()
	open, err := fifo.CreateAndRead(path)
	must.NoError(t, err)
	go func() {
		if r, err := open(); err == nil {
			_, _ = io.Copy(io.Discard, r)
			_ = r.Close()
		}
	}()
	return path
}

// A time of the task that is none is an error at the start, and not a time of 0.
func TestMockDriver_WrongTimes(t *testing.T) {
	ci.Parallel(t)
	for name, config := range map[string]*TaskConfig{
		"run_for":           {Command: Command{RunFor: "soon"}},
		"start_block_for":   {StartBlockFor: "soon"},
		"plugin_exit_after": {PluginExitAfter: "soon"},
		"kill_after":        {KillAfter: "soon"},
	} {
		t.Run(name, func(t *testing.T) {
			d := NewMockDriver(t.Context(), testlog.HCLogger(t))
			task := &drivers.TaskConfig{ID: "web", Name: "web", StdoutPath: os.DevNull, StderrPath: os.DevNull}
			must.NoError(t, task.EncodeConcreteDriverConfig(config))
			_, _, err := d.StartTask(task)
			must.ErrorContains(t, err, name+" soon not a valid duration")
		})
	}
}

func mkTestAllocDir(t *testing.T, h *dtestutil.DriverHarness, logger hclog.Logger, tc *drivers.TaskConfig) func() {
	dir, err := os.MkdirTemp("", "nomad_driver_harness-")
	must.NoError(t, err)

	allocDir := allocdir.NewAllocDir(logger, dir, tc.AllocID)
	must.NoError(t, allocDir.Build())

	tc.AllocDir = allocDir.AllocDir

	taskDir := allocDir.NewTaskDir(tc.Name)
	must.NoError(t, taskDir.Build(false))

	task := &structs.Task{
		Name: tc.Name,
		Env:  tc.Env,
	}

	// no logging
	tc.StdoutPath = os.DevNull
	tc.StderrPath = os.DevNull

	// Create the mock allocation
	alloc := mock.Alloc()
	alloc.ID = tc.AllocID
	if tc.Resources != nil {
		alloc.AllocatedResources.Tasks[task.Name] = tc.Resources.NomadResources
	}

	taskBuilder := taskenv.NewBuilder(mock.Node(), alloc, task, "global")
	dtestutil.SetEnvvars(taskBuilder, drivers.FSIsolationNone, taskDir)

	taskEnv := taskBuilder.Build()
	if tc.Env == nil {
		tc.Env = taskEnv.Map()
	} else {
		for k, v := range taskEnv.Map() {
			if _, ok := tc.Env[k]; !ok {
				tc.Env[k] = v
			}
		}
	}

	return func() {
		allocDir.Destroy()
	}
}
