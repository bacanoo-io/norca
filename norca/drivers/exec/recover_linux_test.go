// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package exec

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	ctestutils "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// An agent that takes over a task which has lost its memory limit says so in its log.
func TestExecDriver_RecoverTask_LostLimits(t *testing.T) {
	ci.Parallel(t)
	ctestutils.ExecCompatible(t)
	ctestutils.CgroupsCompatibleV2(t)
	ctestutils.RequireCgroupsWritable(t)

	logFile, err := os.Create(filepath.Join(t.TempDir(), "log"))
	must.NoError(t, err)
	defer func() { must.NoError(t, logFile.Close()) }()
	log := func() string {
		b, err := os.ReadFile(logFile.Name())
		must.NoError(t, err)
		return string(b)
	}

	d := NewExecDriver(t.Context(), hclog.New(&hclog.LoggerOptions{Output: logFile, Level: hclog.Warn}))
	harness := dtestutil.NewDriverHarness(t, d)
	allocID := uuid.Generate()
	task := &drivers.TaskConfig{AllocID: allocID, ID: uuid.Generate(), Name: "test", Resources: testResources(allocID, "test")}
	must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{Command: "/bin/sleep", Args: []string{"1000"}}))
	defer harness.MkAllocDir(task, false)()

	handle, _, err := harness.StartTask(task)
	must.NoError(t, err)
	defer func() { must.NoError(t, harness.DestroyTask(task.ID, true)) }()

	d.(*Driver).tasks.Delete(task.ID)
	must.NoError(t, harness.RecoverTask(handle))
	must.StrNotContains(t, log(), "lost its memory limit")

	limit := filepath.Join(task.Resources.LinuxResources.CpusetCgroupPath, "memory.max")
	must.NoError(t, os.WriteFile(limit, []byte("max"), 0o644))
	d.(*Driver).tasks.Delete(task.ID)
	must.NoError(t, harness.RecoverTask(handle))
	must.StrContains(t, log(), "lost its memory limit")
	must.StrContains(t, log(), allocID)
}
