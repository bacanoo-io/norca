// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package java

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/hclutils"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	basePlug "github.com/bacanoo-io/norca/norca/plugins/base"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/shoenig/test/must"
)

func TestJavaDriver_Namespaces(t *testing.T) {
	ci.Parallel(t)
	javaCompatible(t)
	ctestutil.RequireCgroupsWritable(t)

	dtestutil.TaskNamespaceConformanceTests(t, func(t *testing.T, pidMode, ipcMode string) *dtestutil.NamespaceTask {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		harness := dtestutil.NewDriverHarness(t, NewDriver(ctx, testlog.HCLogger(t)))

		// The defaults of the plugin, which a driver without SetConfig does not have,
		// and that the host may be shared.
		var config Config
		hclutils.NewConfigParser(configSpec).ParseHCL(t, `config {
			allow_host_pid_mode = true
			allow_host_ipc_mode = true
		}`, &config)
		var data []byte
		must.NoError(t, basePlug.MsgPackEncode(&data, &config))
		must.NoError(t, harness.SetConfig(&basePlug.Config{PluginConfig: data}))

		task := basicTask(t, "demo-app", &TaskConfig{
			Class:   "Hello",
			Args:    []string{"600"},
			ModePID: pidMode,
			ModeIPC: ipcMode,
		})
		t.Cleanup(harness.MkAllocDir(task, false))
		copyFile("./test-resources/Hello.class", filepath.Join(task.TaskDir().Dir, "Hello.class"), t)

		handle, _, err := harness.StartTask(task)
		must.NoError(t, err)
		t.Cleanup(func() {
			if err := harness.DestroyTask(task.ID, true); err != nil {
				t.Errorf("the task is left behind: %v", err)
			}
		})
		var state TaskState
		must.NoError(t, handle.GetDriverState(&state))
		return &dtestutil.NamespaceTask{Harness: harness, ID: task.ID, Pid: state.Pid}
	})
}
