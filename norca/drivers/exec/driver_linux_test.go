// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package exec

import (
	"context"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	ctestutils "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/hclutils"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	basePlug "github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/shoenig/test/must"
)

// newDefaultHarness returns a harness of the driver as a client runs it that does not
// configure the plugin. A driver without SetConfig has not even the defaults.
func newDefaultHarness(t *testing.T) *dtestutil.DriverHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	harness := dtestutil.NewDriverHarness(t, NewExecDriver(ctx, testlog.HCLogger(t)))

	var config Config
	hclutils.NewConfigParser(configSpec).ParseHCL(t, `config {}`, &config)
	setPluginConfig(t, harness, &config)
	return harness
}

// allowHostNamespaces lets jobs share the host's namespaces.
func allowHostNamespaces(t *testing.T, harness *dtestutil.DriverHarness) {
	t.Helper()
	var config Config
	hclutils.NewConfigParser(configSpec).ParseHCL(t, `config {
		allow_host_pid_mode = true
		allow_host_ipc_mode = true
	}`, &config)
	setPluginConfig(t, harness, &config)
}

func setPluginConfig(t *testing.T, harness *dtestutil.DriverHarness, config any) {
	t.Helper()
	var data []byte
	must.NoError(t, basePlug.MsgPackEncode(&data, config))
	must.NoError(t, harness.SetConfig(&basePlug.Config{PluginConfig: data}))
}

// startTask starts the task and returns the number of its main process.
func startTask(t *testing.T, harness *dtestutil.DriverHarness, task *drivers.TaskConfig) int {
	t.Helper()
	handle, _, err := harness.StartTask(task)
	must.NoError(t, err)
	t.Cleanup(func() {
		if err := harness.DestroyTask(task.ID, true); err != nil && !strings.Contains(err.Error(), drivers.ErrTaskNotFound.Error()) {
			t.Errorf("task %s is left behind: %v", task.Name, err)
		}
	})
	// The state of the raw_exec driver has the same fields.
	var state TaskState
	must.NoError(t, handle.GetDriverState(&state))
	must.Positive(t, state.Pid)
	return state.Pid
}

func TestExecDriver_Namespaces(t *testing.T) {
	ci.Parallel(t)
	ctestutils.ExecCompatible(t)
	ctestutils.RequireCgroupsWritable(t)

	newTask := func(t *testing.T, harness *dtestutil.DriverHarness, pidMode, ipcMode string) *drivers.TaskConfig {
		allocID := uuid.Generate()
		task := &drivers.TaskConfig{
			AllocID:   allocID,
			ID:        uuid.Generate(),
			Name:      "sleep",
			Resources: testResources(allocID, "sleep"),
		}
		must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{
			Command: "/bin/sleep",
			Args:    []string{"600"},
			ModePID: pidMode,
			ModeIPC: ipcMode,
		}))
		t.Cleanup(harness.MkAllocDir(task, false))
		return task
	}

	dtestutil.TaskNamespaceConformanceTests(t, func(t *testing.T, pidMode, ipcMode string) *dtestutil.NamespaceTask {
		harness := newDefaultHarness(t)
		allowHostNamespaces(t, harness)
		task := newTask(t, harness, pidMode, ipcMode)
		pid := startTask(t, harness, task)
		return &dtestutil.NamespaceTask{Harness: harness, ID: task.ID, Pid: pid}
	})

	t.Run("host not allowed", func(t *testing.T) {
		harness := newDefaultHarness(t)
		for _, modes := range [][2]string{{"host", ""}, {"", "host"}} {
			_, _, err := harness.StartTask(newTask(t, harness, modes[0], modes[1]))
			must.ErrorContains(t, err, "shares a namespace of the host")
			must.False(t, structs.IsRecoverable(err), must.Sprint("the task would be started again and again"))
		}
	})
}
