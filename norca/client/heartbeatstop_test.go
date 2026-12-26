// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	cstate "github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"github.com/stretchr/testify/require"
)

func TestHeartbeatStop_allocHook(t *testing.T) {
	ci.Parallel(t)

	// a client without servers is disconnected from the start
	client, cleanupC1 := TestClient(t, nil)
	defer cleanupC1()

	// an allocation, with a tiny lease
	d := 1 * time.Microsecond
	alloc := &structs.Allocation{
		ID:        uuid.Generate(),
		TaskGroup: "foo",
		Job: &structs.Job{
			TaskGroups: []*structs.TaskGroup{
				{
					Name:                      "foo",
					StopAfterClientDisconnect: &d,
				},
			},
		},
		Resources: &structs.Resources{
			CPU:      100,
			MemoryMB: 100,
			DiskMB:   0,
		},
	}

	// the tiny lease causes the watch loop to destroy it
	require.NoError(t, client.addAlloc(alloc, "", nil))
	runner, err := client.getAllocRunner(alloc.ID)
	require.NoError(t, err)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return runner.IsDestroyed() && !client.heartbeatStop.watching(alloc.ID)
	}), wait.Timeout(20*time.Second), wait.Gap(10*time.Millisecond)))
}

// watching reports whether the watch loop has the allocation, read under the
// lock it writes the map with.
func (h *heartbeatStop) watching(allocID string) bool {
	h.lock.RLock()
	defer h.lock.RUnlock()
	_, ok := h.allocs[allocID]
	return ok
}

// stopAfter returns the time that the watch loop has for the allocation, 0 when it has none.
func (h *heartbeatStop) stopAfter(allocID string) time.Duration {
	h.lock.RLock()
	defer h.lock.RUnlock()
	if w := h.allocs[allocID]; w != nil {
		return w.stopAfter
	}
	return 0
}

// destroyRecorder is an alloc runner that records its destruction.
type destroyRecorder struct {
	*emptyAllocRunner
	destroyed func()
}

func (r *destroyRecorder) DestroyDisconnected() { r.destroyed() }

// TestHeartbeatStop_StopsEveryDueAlloc checks that the watch loop stops all
// the allocations that are due, more than one at once, also while other
// allocations keep registering.
func TestHeartbeatStop_StopsEveryDueAlloc(t *testing.T) {
	ci.Parallel(t)

	var mu sync.Mutex
	destroyed := map[string]bool{}
	getRunner := func(id string) (interfaces.AllocRunner, error) {
		if id == "gone" {
			return nil, errors.New("alloc not found")
		}
		return &destroyRecorder{emptyAllocRunner: &emptyAllocRunner{allocState: &cstate.State{}}, destroyed: func() {
			mu.Lock()
			defer mu.Unlock()
			destroyed[id] = true
		}}, nil
	}
	shutdownCh := make(chan struct{})
	defer close(shutdownCh)
	h := newHeartbeatStop(getRunner, nil, state.NoopDB{}, testlog.HCLogger(t), shutdownCh)
	go h.watch()

	alloc := func(id string, d time.Duration) *structs.Allocation {
		return &structs.Allocation{ID: id, TaskGroup: "g", Job: &structs.Job{
			TaskGroups: []*structs.TaskGroup{{Name: "g", StopAfterClientDisconnect: &d}},
		}}
	}
	for _, id := range []string{"a", "b", "c", "gone"} {
		h.allocHook(alloc(id, 100*time.Millisecond))
	}

	// another allocation registers again and again; it must not hold the
	// checks back
	busy := alloc("busy", time.Hour)
	stopBusy := make(chan struct{})
	busyDone := make(chan struct{})
	go func() {
		defer close(busyDone)
		for {
			select {
			case <-stopBusy:
				return
			case <-time.After(10 * time.Millisecond):
				h.allocHook(busy)
			}
		}
	}()
	defer func() { close(stopBusy); <-busyDone }()

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			mu.Lock()
			defer mu.Unlock()
			return destroyed["a"] && destroyed["b"] && destroyed["c"]
		}),
		wait.Timeout(3*time.Second),
		wait.Gap(20*time.Millisecond),
	), must.Sprint("not every due allocation was stopped"))

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return !h.watching("gone") && !h.watching("a") }),
		wait.Timeout(3*time.Second),
	), must.Sprint("a stopped allocation, or one without a runner, is still watched"))
	must.True(t, h.watching("busy"))
}

// An allocation that comes while the client shuts down does not wait for the watcher, which has
// ended.
func TestHeartbeatStop_allocHook_Shutdown(t *testing.T) {
	ci.Parallel(t)

	shutdownCh := make(chan struct{})
	close(shutdownCh)
	h := newHeartbeatStop(nil, nil, state.NoopDB{}, testlog.HCLogger(t), shutdownCh)
	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Minute)

	done := make(chan struct{})
	go func() {
		h.allocHook(alloc)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the hook waits for a watcher that has ended")
	}
}

// An update in place adds, changes and removes stop_after_client_disconnect.
func TestHeartbeatStop_UpdateInPlace(t *testing.T) {
	ci.Parallel(t)

	client, cleanup := TestClient(t, nil)
	defer cleanup()
	alloc := mock.Alloc()
	alloc.NodeID = client.NodeID()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Driver, task.Config, task.Services = "mock_driver", map[string]any{"run_for": "100s"}, nil
	alloc.Job.TaskGroups[0].Services = nil
	must.NoError(t, client.addAlloc(alloc, "", nil))

	interval := func() time.Duration { return client.heartbeatStop.stopAfter(alloc.ID) }
	send := func(stopAfter *time.Duration) {
		alloc = alloc.Copy()
		alloc.Job = alloc.Job.Copy()
		alloc.Job.TaskGroups[0].StopAfterClientDisconnect = stopAfter
		client.updateAlloc(alloc)
	}
	update := func(stopAfter *time.Duration, want time.Duration) {
		t.Helper()
		send(stopAfter)
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return interval() == want }),
			wait.Timeout(5*time.Second), wait.Gap(5*time.Millisecond)),
			must.Sprintf("the client stops the allocation after %v, want %v", interval(), want))
	}
	must.Eq(t, 0, interval())
	update(pointer.Of(time.Hour), time.Hour)
	update(pointer.Of(2*time.Hour), 2*time.Hour)
	update(nil, 0)

	// The runner may still have the update before the last one
	for range 100 {
		update(pointer.Of(time.Minute), time.Minute)
		send(pointer.Of(time.Hour))
		update(pointer.Of(time.Minute), time.Minute)
		time.Sleep(time.Millisecond)
		must.Eq(t, time.Minute, interval())
	}
}
