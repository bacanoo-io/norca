// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rawexec

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testtask"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
)

// A driver that does not know the task stops it by what was saved before the start, on each
// system.
func TestRawExecDriver_StopLeftover(t *testing.T) {
	ci.Parallel(t)
	allocID := uuid.Generate()
	start := func() (*drivers.TaskStart, <-chan *drivers.ExitResult) {
		harness := dtestutil.NewDriverHarness(t, newEnabledRawExecDriver(t))
		t.Cleanup(harness.Kill)
		task := &drivers.TaskConfig{
			AllocID: allocID, ID: uuid.Generate(), Name: "sleep-" + uuid.Short(),
			Env: map[string]string{taskenv.AllocID: allocID, taskenv.CgroupParent: "testing.slice"},
		}
		task.Env[taskenv.TaskName] = task.Name
		task.Resources = &drivers.Resources{
			NomadResources: &structs.AllocatedTaskResources{},
			LinuxResources: &drivers.LinuxResources{
				CpusetCgroupPath: filepath.Join(cgutil.CgroupRoot, "testing.slice", cgutil.CgroupScope(allocID, task.Name)),
			},
		}
		must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{Command: testtask.Path(), Args: []string{"sleep", "60s"}}))
		testtask.SetTaskConfigEnv(task)
		t.Cleanup(harness.MkAllocDir(task, false))
		_, _, err := harness.StartTask(task)
		must.NoError(t, err)
		t.Cleanup(func() { _ = harness.DestroyTask(task.ID, true) })
		exited, err := harness.WaitTask(context.Background(), task.ID)
		must.NoError(t, err)
		return drivers.NewTaskStart(task), exited
	}
	first, ended := start()
	_, otherEnded := start()

	restarted := newEnabledRawExecDriver(t)
	found, err := restarted.StopLeftover(context.Background(), first, 100*time.Millisecond, "")
	must.NoError(t, err)
	must.True(t, found)
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the task still runs")
	}
	select {
	case result := <-otherEnded:
		t.Fatalf("another task of the allocation is stopped: %v", result)
	case <-time.After(500 * time.Millisecond):
	}

	found, err = restarted.StopLeftover(context.Background(), first, 0, "")
	must.NoError(t, err)
	must.False(t, found)

	// Without cgroups nothing tells of a task whose executor has ended
	withoutCgroups := newEnabledRawExecDriver(t)
	withoutCgroups.config.NoCgroups = true
	lost := *first
	lost.StateLost = true
	_, err = withoutCgroups.StopLeftover(context.Background(), &lost, 0, "")
	must.ErrorIs(t, err, drivers.ErrLeftoverUnknown)
}
