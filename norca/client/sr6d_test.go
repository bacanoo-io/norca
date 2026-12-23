// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func sr6dAlloc(client *Client, stopAfter time.Duration) *structs.Allocation {
	alloc := mock.Alloc()
	alloc.NodeID = client.NodeID()
	tg := alloc.Job.TaskGroups[0]
	if stopAfter > 0 {
		tg.StopAfterClientDisconnect = pointer.Of(stopAfter)
	}
	tg.Services, tg.Networks = nil, nil
	tg.Tasks[0].Driver, tg.Tasks[0].Config, tg.Tasks[0].Services = "mock_driver", map[string]any{"run_for": "100s"}, nil
	tg.Tasks[0].KillTimeout = time.Millisecond
	return alloc
}

// The loop that follows the servers adds, updates and removes allocations while others are
// due, and the client may shut down in the middle. The loop never hangs, and each allocation
// that is still there is stopped.
func TestHeartbeatStop_AddUpdateRemoveWhileDue(t *testing.T) {
	for name, shutdownAt := range map[string]int{"runs on": -1, "shuts down": 40} {
		t.Run(name, func(t *testing.T) {
			client, cleanup := TestClient(t, nil)
			done, down := make(chan struct{}), make(chan struct{})
			due := map[string]bool{}
			go func() {
				defer close(done)
				var last *structs.Allocation
				for i := range 120 {
					if i == shutdownAt {
						go func() { defer close(down); _ = cleanup() }()
					}
					alloc := sr6dAlloc(client, time.Duration(i%4)*2*time.Millisecond) // every fourth without
					if err := client.addAlloc(alloc, "", nil); err != nil && shutdownAt < 0 {
						t.Error(err)
					}
					due[alloc.ID] = i%4 > 0
					if last != nil {
						switch i % 3 {
						case 0: // removed by the servers
							client.removeAlloc(last.ID)
							delete(due, last.ID)
						case 1: // now with another time
							update := last.Copy()
							update.AllocModifyIndex++
							update.Job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(3 * time.Millisecond)
							client.updateAlloc(update)
							due[last.ID] = true
						}
					}
					last = alloc
				}
			}()
			select {
			case <-done:
			case <-time.After(60 * time.Second):
				t.Fatal("the loop hangs")
			}
			if shutdownAt >= 0 {
				select {
				case <-down:
				case <-time.After(60 * time.Second):
					t.Fatal("the shutdown hangs")
				}
				return
			}
			deadline := time.Now().Add(30 * time.Second)
			for id, stops := range due {
				ar, err := client.getAllocRunner(id)
				if !stops || err != nil {
					continue
				}
				for !ar.IsDestroyed() && time.Now().Before(deadline) {
					time.Sleep(20 * time.Millisecond)
				}
				must.True(t, ar.IsDestroyed(), must.Sprint("an allocation that is due is not stopped"))
			}
			must.NoError(t, cleanup())
		})
	}
}

// A job gets a shorter stop_after_client_disconnect while its client is away. The allocation is
// updated by the message with which the client reconnects: from then on the new time holds.
func TestHeartbeatStop_UpdateByReconnect(t *testing.T) {
	ci.Parallel(t)
	client, cleanup := TestClient(t, nil)
	defer func() { _ = cleanup() }()
	alloc := sr6dAlloc(client, time.Hour)
	must.NoError(t, client.addAlloc(alloc, "", nil))
	update := alloc.Copy()
	update.AllocModifyIndex++
	update.ClientStatus = structs.AllocClientStatusUnknown
	update.Job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Minute)
	client.updateAlloc(update)
	time.Sleep(200 * time.Millisecond)
	client.heartbeatStop.lock.RLock()
	defer client.heartbeatStop.lock.RUnlock()
	must.Eq(t, time.Minute, client.heartbeatStop.allocInterval[alloc.ID])
}

// The client starts again after the time of an allocation is over. It stops the task, which
// ran on without a client, and does not forget the runner. Another allocation runs on.
func TestClient_RestoreDueAlloc(t *testing.T) {
	ci.Parallel(t)
	if runtime.GOOS == "windows" {
		t.Skip("the task is a shell script")
	}
	client, cleanup := TestClient(t, func(c *config.Config) {
		c.DevMode = false
		c.Options["driver.raw_exec.enable"] = "1"
	})
	defer func() { _ = cleanup() }()

	dir := t.TempDir()
	lines := func(alloc *structs.Allocation) int {
		text, _ := os.ReadFile(filepath.Join(dir, alloc.ID))
		return bytes.Count(text, []byte("\n"))
	}
	runsOn := func(alloc *structs.Allocation) bool {
		before := lines(alloc)
		time.Sleep(500 * time.Millisecond)
		return lines(alloc) > before
	}
	var allocs []*structs.Allocation
	for range 2 {
		alloc := sr6dAlloc(client, 0)
		task := alloc.Job.TaskGroups[0].Tasks[0]
		task.Driver, task.Config = "raw_exec", map[string]any{"command": "/bin/sh",
			"args": []string{"-c", "while true; do echo x >> " + filepath.Join(dir, alloc.ID) + "; sleep 0.05; done"}}
		must.NoError(t, client.addAlloc(alloc, "", nil))
		allocs = append(allocs, alloc)
	}
	due, other := allocs[0], allocs[1]
	for _, alloc := range allocs {
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return lines(alloc) > 0 }),
			wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))
	}

	// As a restart of the client: the runners are gone, the tasks and the state on disk stay
	for _, alloc := range allocs {
		ar, err := client.getAllocRunner(alloc.ID)
		must.NoError(t, err)
		ar.Shutdown()
		<-ar.ShutdownCh()
		client.allocLock.Lock()
		delete(client.allocs, alloc.ID)
		client.allocLock.Unlock()
		must.True(t, runsOn(alloc))
	}
	stored := due.Copy()
	stored.Job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Nanosecond)
	must.NoError(t, client.stateDB.PutAllocation(stored))
	must.NoError(t, client.restoreState())

	ar, err := client.getAllocRunner(due.ID)
	must.NoError(t, err, must.Sprint("the client does not know the runner"))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(ar.IsDestroyed), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))
	must.Eq(t, structs.AllocClientStatusComplete, ar.AllocState().ClientStatus)
	must.False(t, runsOn(due), must.Sprint("the task is not stopped"))
	must.True(t, runsOn(other), must.Sprint("the other task is stopped"))

	ar, err = client.getAllocRunner(other.ID)
	must.NoError(t, err)
	ar.Destroy()
	<-ar.DestroyCh()
}
