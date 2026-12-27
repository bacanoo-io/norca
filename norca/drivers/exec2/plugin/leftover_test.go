// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package plugin

import (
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
