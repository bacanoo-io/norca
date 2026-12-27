// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package client

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/helper/badgerdb"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/singleton"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// removeState removes the state database, as an operator does when it does not open. The ID of
// the node is in a file beside it and stays.
func removeState(t *testing.T, c *Client, _ string) {
	must.NoError(t, os.RemoveAll(filepath.Join(c.GetConfig().StateDir, "state")))
}

// removeAll removes the state database and the directory of the allocation, as an operator does who
// resets the client by hand.
func removeAll(t *testing.T, c *Client, allocID string) {
	removeState(t, c, allocID)
	dir := filepath.Join(c.GetConfig().AllocDir, allocID)
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	must.NoError(t, err)
	for _, line := range strings.Split(string(mounts), "\n") {
		if fields := strings.Fields(line); len(fields) > 4 && strings.HasPrefix(fields[4], dir) {
			must.NoError(t, syscall.Unmount(fields[4], syscall.MNT_DETACH))
		}
	}
	must.NoError(t, os.RemoveAll(dir))
}

// tellServers lets the servers have the start of the tasks as an hour ago.
func tellServers(t *testing.T, c *Client, alloc *structs.Allocation) {
	begin := time.Now().Add(-time.Hour)
	started := []*structs.TaskEvent{{Type: structs.TaskStarted, Time: begin.UnixNano()}}
	states := map[string]*structs.TaskState{
		"t":       {State: structs.TaskStateRunning, StartedAt: begin, Events: started},
		"prepare": {State: structs.TaskStateDead, StartedAt: begin, FinishedAt: begin.Add(time.Second), Events: started},
	}
	args := structs.AllocUpdateRequest{
		Alloc:        []*structs.Allocation{{ID: alloc.ID, NodeID: alloc.NodeID, ClientStatus: alloc.ClientStatus, TaskStates: states}},
		WriteRequest: structs.WriteRequest{Region: c.Region(), AuthToken: c.secretNodeID()},
	}
	must.NoError(t, c.GetConfig().RPCHandler.RPC("Node.UpdateAlloc", &args, &structs.GenericResponse{}))
}

// damageState makes an entry of the allocation one that does not decode.
func damageState(entry string) func(t *testing.T, c *Client, allocID string) {
	return func(t *testing.T, c *Client, allocID string) {
		db, err := badgerdb.Open(badgerdb.Options{Path: filepath.Join(c.GetConfig().StateDir, "state")}, badgerdb.Client)
		must.NoError(t, err)
		must.NoError(t, db.Update(func(txn *badger.Txn) error {
			return txn.Set([]byte("a\x00"+allocID+"\x00"+entry), []byte{0xc1})
		}))
		must.NoError(t, db.Close())
	}
}

// killTask ends the executor of the task and its process: nothing tells of them any more.
func killTask(t *testing.T, allocID string, processes func() []int) {
	executors := processesWith(t, "executor", allocID)
	for _, pid := range append(executors, processes()...) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(processes()) == 0 }),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
}

// The servers have an allocation as running, and the client comes back without its state. The
// task runs once, watched by the client, or the servers hear that the allocation failed.
func TestClient_StateLost(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name string
		lose func(t *testing.T, c *Client, allocID string)

		stop bool // the job is stopped while the client is away
		kill bool // the task ends while the client is away

		// boot is how long ago the machine was started, when it matters. The servers have the
		// start of the task as an hour ago then.
		boot time.Duration

		prepared int    // how often the prestart task ran, in the end
		status   string // of the allocation, in the end
		event    string
	}{
		{name: "database removed", lose: removeState,
			prepared: 1, status: structs.AllocClientStatusRunning, event: "The process that was left is stopped, and the task starts again"},
		{name: "database removed and job stopped", lose: removeState, stop: true,
			prepared: 1, status: structs.AllocClientStatusComplete, event: "The process that was left is stopped"},
		{name: "database removed, job stopped, and nothing left", lose: removeState, stop: true, kill: true,
			prepared: 1, status: structs.AllocClientStatusFailed},
		{name: "database removed, and no way to look", lose: removeState, kill: true,
			prepared: 1, status: structs.AllocClientStatusFailed, event: "is not known"},
		{name: "all removed, and the machine started since", lose: removeAll, kill: true, boot: time.Second,
			prepared: 2, status: structs.AllocClientStatusRunning, event: "this machine was started at"},
		{name: "all removed, and the machine not started since", lose: removeAll, kill: true, boot: 2 * time.Hour,
			prepared: 1, status: structs.AllocClientStatusFailed, event: "is not known"},
		{name: "database removed, and the machine started since", lose: removeState, kill: true, boot: time.Second,
			prepared: 1, status: structs.AllocClientStatusFailed, event: "is not known"},
		{name: "all removed, and the task runs in spite of the clock", lose: removeAll, boot: time.Second,
			prepared: 2, status: structs.AllocClientStatusRunning, event: "The process that was left is stopped, and the task starts again"},
		{name: "task state does not read", lose: damageState("t\x00t\x00local_state"),
			prepared: 1, status: structs.AllocClientStatusRunning, event: "starts again"},
		{name: "network status does not read", lose: damageState("network_status"),
			prepared: 1, status: structs.AllocClientStatusRunning, event: "starts again"},
		{name: "allocation does not read", lose: damageState("alloc"),
			prepared: 1, status: structs.AllocClientStatusRunning, event: "starts again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			if tc.kill && !tc.stop && cgutil.UseV2 {
				t.Skip("the cgroup of the task tells that nothing is left")
			}
			server, _, cleanup := testServer(t, nil)
			t.Cleanup(cleanup)
			testutil.WaitForLeader(t, server.RPC)
			first, cleanupClient := TestClient(t, func(c *config.Config) {
				c.DevMode = false
				c.RPCHandler = server
				c.Options = map[string]string{
					"driver.raw_exec.enable": "1",
					"fingerprint.denylist":   "env_aws,env_azure,env_digitalocean,env_gce", // each waits for an answer
				}
			})
			t.Cleanup(func() { _ = cleanupClient() })
			waitTilNodeReady(first, t)

			mark := fmt.Sprintf("1000.%d", time.Now().UnixNano())
			processes := func() []int { return processesWith(t, "sleep", mark) }
			t.Cleanup(func() {
				for _, pid := range processes() {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			job := mock.MinJob()
			job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
			job.TaskGroups[0].RestartPolicy = &structs.RestartPolicy{Attempts: 5, Interval: time.Hour, Delay: time.Second, Mode: structs.RestartPolicyModeFail}
			task := job.TaskGroups[0].Tasks[0]
			task.Name, task.Driver = "t", "raw_exec"
			task.RestartPolicy = nil // that of the group
			prepare := task.Copy()
			prepare.Name, prepare.Lifecycle = "prepare", &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart}
			prepare.Config = map[string]any{"command": "/bin/sh", "args": []string{"-c", `echo made >> "$NORCA_ALLOC_DIR/made"`}}
			job.TaskGroups[0].Tasks = append(job.TaskGroups[0].Tasks, prepare)
			task.Config = map[string]any{"command": "/bin/sh", "args": []string{"-c", `[ "$(cat "$NORCA_ALLOC_DIR/made")" = made ] && exec sleep ` + mark}}
			testutil.RegisterJob(t, server.RPC, job)
			testutil.WaitForJobAllocStatus(t, server.RPC, job, map[string]int{structs.AllocClientStatusRunning: 1})
			inState := func() *structs.Allocation {
				allocs, err := server.State().AllocsByJob(nil, job.Namespace, job.ID, true)
				must.NoError(t, err)
				must.Len(t, 1, allocs)
				return allocs[0]
			}
			id := inState().ID
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
				return len(processes()) == 1 && inState().TaskStates["t"].State == structs.TaskStateRunning
			}), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))

			must.NoError(t, first.Shutdown())
			tc.lose(t, first, id)
			old := processes()
			must.Len(t, 1, old)
			if tc.kill {
				killTask(t, id, processes)
			}
			if tc.stop {
				var resp structs.JobDeregisterResponse
				must.NoError(t, server.RPC("Job.Deregister", &structs.JobDeregisterRequest{JobID: job.ID,
					WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &resp))
				must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return inState().ServerTerminalStatus() }),
					wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))
			}

			conf := first.GetConfig().Copy()
			if tc.boot != 0 {
				tellServers(t, first, inState())
				conf.BootTime = time.Now().Add(-tc.boot)
			}
			conf.PluginSingletonLoader = singleton.NewSingletonLoader(testlog.HCLogger(t), conf.PluginLoader)
			second, err := NewClient(conf, first.consulCatalog, nil, first.consulService, nil)
			must.NoError(t, err)
			t.Cleanup(func() { _ = second.Shutdown() })

			text := func() string {
				var texts []string
				for _, event := range inState().TaskStates["t"].Events {
					texts = append(texts, event.DisplayMessage)
				}
				return strings.Join(texts, "\n")
			}
			most := 0
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
				now := processes()
				most = max(most, len(now))
				ends := tc.status == structs.AllocClientStatusRunning && (len(now) != 1 || now[0] == old[0])
				return !ends && inState().ClientStatus == tc.status && strings.Contains(text(), tc.event)
			}), wait.Timeout(60*time.Second), wait.Gap(50*time.Millisecond)), must.Func(func() string {
				return fmt.Sprintf("status %s, processes %v (before %v), events:\n%s", inState().ClientStatus, processes(), old, text())
			}))
			must.LessEq(t, 1, most, must.Sprint("the task ran twice at the same time"))

			// What the prestart task made for the other one is made again only when it is gone
			runs := 0
			for _, event := range inState().TaskStates["prepare"].Events {
				if event.Type == structs.TaskStarted {
					runs++
				}
			}
			must.Eq(t, tc.prepared, runs)
			if tc.status != structs.AllocClientStatusRunning {
				must.SliceEmpty(t, processes())
				return
			}

			// The new process is watched: the task starts again when it ends
			now := processes()
			must.NoError(t, syscall.Kill(now[0], syscall.SIGKILL))
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
				again := processes()
				return len(again) == 1 && again[0] != now[0]
			}), wait.Timeout(60*time.Second), wait.Gap(50*time.Millisecond)))
		})
	}
}
