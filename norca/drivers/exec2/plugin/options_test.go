// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package plugin

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	ctests "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// The directories of the task are unveiled, not those that the job names in its environment.
func TestSetOptions_DefaultDirs(t *testing.T) {
	ci.Parallel(t)
	p := New(testlog.HCLogger(t)).(*Plugin)
	p.config = &Config{UnveilDefaults: true, UnveilPaths: []string{"r:/srv"}}
	config := &drivers.TaskConfig{
		Name: "web", AllocDir: "/data/alloc/a1",
		Env: map[string]string{"NORCA_TASK_DIR": "/", "NORCA_ALLOC_DIR": "/etc", "NORCA_SECRETS_DIR": "/root"},
	}
	must.NoError(t, config.EncodeConcreteDriverConfig(&TaskConfig{Command: "id"}))
	opts, err := p.setOptions(config)
	must.NoError(t, err)
	must.Eq(t, []string{
		"r:/srv",
		"rwxc:/data/alloc/a1/web/local",
		"rwxc:/data/alloc/a1/alloc",
		"rwxc:/data/alloc/a1/web/secrets",
		"rwxc:/data/alloc/a1/web/tmp",
	}, opts.UnveilPaths)
}

// A task without logs writes to the null device.
func TestFunctional_LogsDisabled(t *testing.T) {
	ci.Parallel(t)
	ctests.RequireRoot(t)
	allocID, name := uuid.Generate(), "no_logs_"+uuid.Short()
	task := &drivers.TaskConfig{
		User: "norca:80000", ID: uuid.Generate(), Name: name, AllocID: allocID, Resources: basicResources(allocID, name),
	}
	must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{Command: "sh", Args: []string{"-c", "echo text; exit 3"}}))
	harness := newTestHarness(t, &Config{UnveilDefaults: true})
	defer harness.MkAllocDir(task, false)()
	task.StdoutPath, task.StderrPath = os.DevNull, os.DevNull
	_, _, err := harness.StartTask(task)
	must.NoError(t, err)
	defer func() { _ = harness.DestroyTask(task.ID, true) }()

	waitCh, err := harness.WaitTask(context.Background(), task.ID)
	must.NoError(t, err)
	select {
	case result := <-waitCh:
		must.Eq(t, 3, result.ExitCode, debugExitResult(result))
	case <-time.After(10 * time.Second):
		t.Fatal("the task does not end")
	}
}
