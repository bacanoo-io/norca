// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// trackedCgroups makes the cgroups of an allocation when it is added, as the managers do.
type trackedCgroups struct {
	lock           sync.Mutex
	added          chan struct{}
	adds, removals int
}

func newTrackedCgroups() *trackedCgroups { return &trackedCgroups{added: make(chan struct{})} }

func (c *trackedCgroups) Init() {}

func (c *trackedCgroups) AddAlloc(*structs.Allocation) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.adds++; c.adds == 1 {
		close(c.added)
	}
}

func (c *trackedCgroups) RemoveAlloc(string) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.removals++
}

func (c *trackedCgroups) CgroupPathFor(string, string) cgutil.CgroupPathGetter {
	return func(ctx context.Context) (string, error) {
		select {
		case <-c.added:
			return "", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func (c *trackedCgroups) counts() (adds, removals int) {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.adds, c.removals
}

// TestAllocRunner_Restore_StoppedCgroups: the client starts again while a stopped allocation
// ends. The poststop task, which is still to start, has its cgroup and runs. A later restore
// with nothing left to run makes no cgroups.
func TestAllocRunner_Restore_StoppedCgroups(t *testing.T) {
	ci.Parallel(t)

	alloc := mock.LifecycleAllocFromTasks([]mock.LifecycleTaskDef{
		{Name: "main", RunFor: "100s"},
		{Name: "post", RunFor: "1s", Hook: structs.TaskLifecycleHookPoststop},
	})
	alloc.Job.Type = structs.JobTypeService

	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	conf.StateDB = state.NewMemDB(conf.Logger)

	first, err := NewAllocRunner(conf)
	must.NoError(t, err)
	go first.Run()
	defer destroy(first)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return first.AllocState().TaskStates["main"].State == structs.TaskStateRunning }),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))
	first.Shutdown()
	mustEnd(t, first.ShutdownCh())

	// The stop came from the servers before the client ended.
	stopped := alloc.Copy()
	stopped.DesiredStatus = structs.AllocDesiredStatusStop
	conf.Alloc = stopped

	restore := func() (*allocRunner, *trackedCgroups) {
		cgroups := newTrackedCgroups()
		conf.CpusetManager = cgroups
		runner, err := NewAllocRunner(conf)
		must.NoError(t, err)
		ar := runner.(*allocRunner)
		must.NoError(t, ar.Restore())
		go ar.Run()
		return ar, cgroups
	}

	second, cgroups := restore()
	defer destroy(second)
	mustEnd(t, second.WaitCh())
	post := second.AllocState().TaskStates["post"]
	must.Eq(t, structs.TaskStateDead, post.State)
	must.False(t, post.Failed)
	must.False(t, post.StartedAt.IsZero(), must.Sprint("the poststop task did not run"))
	adds, removals := cgroups.counts()
	must.Eq(t, 1, adds)
	must.Eq(t, 1, removals)

	third, cgroups := restore()
	defer destroy(third)
	mustEnd(t, third.WaitCh())
	adds, _ = cgroups.counts()
	must.Zero(t, adds)
}

func mustEnd(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatal("the runner of the allocation does not end")
	}
}
