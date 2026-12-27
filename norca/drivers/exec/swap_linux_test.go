// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package exec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	ctestutils "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/shoenig/test/must"
)

// TestExecDriver_NoSwap checks that the kernel lets a task with a memory limit use no
// swap. Needs cgroups v2.
func TestExecDriver_NoSwap(t *testing.T) {
	ci.Parallel(t)
	ctestutils.ExecCompatible(t)
	ctestutils.CgroupsCompatibleV2(t)

	for name, memory := range map[string]structs.AllocatedMemoryResources{
		"memory":     {MemoryMB: 32},
		"memory_max": {MemoryMB: 32, MemoryMaxMB: 48},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			harness := dtestutil.NewDriverHarness(t, NewExecDriver(ctx, testlog.HCLogger(t)))
			allocID := uuid.Generate()
			task := &drivers.TaskConfig{
				AllocID:   allocID,
				ID:        uuid.Generate(),
				Name:      "swap",
				Resources: testResources(allocID, "swap"),
			}
			task.Resources.NomadResources.Memory = memory
			must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{Command: "/bin/sleep", Args: []string{"600"}}))
			t.Cleanup(harness.MkAllocDir(task, false))

			_, _, err := harness.StartTask(task)
			must.NoError(t, err)
			t.Cleanup(func() { _ = harness.DestroyTask(task.ID, true) })

			limit, err := os.ReadFile(filepath.Join(task.Resources.LinuxResources.CpusetCgroupPath, "memory.swap.max"))
			if errors.Is(err, os.ErrNotExist) {
				t.Skip("Test requires a kernel with swap accounting")
			}
			must.NoError(t, err)
			must.Eq(t, "0", strings.TrimSpace(string(limit)))
		})
	}
}
