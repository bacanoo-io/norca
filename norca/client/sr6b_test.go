// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"os"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// Allocations with stop_after_client_disconnect come while others are due.
func TestHeartbeatStop_AddWhileDue(t *testing.T) {
	if os.Getenv("NORCA_REVIEW_RED") != "1" {
		t.Skip("open finding of the review")
	}
	client, _ := TestClient(t, nil) // no cleanup: it would wait for ever
	done := make(chan struct{})
	n := 0
	go func() {
		defer close(done)
		for n = range 100 {
			alloc := mock.Alloc()
			alloc.NodeID = client.NodeID()
			tg := alloc.Job.TaskGroups[0]
			tg.StopAfterClientDisconnect = pointer.Of(3 * time.Millisecond)
			tg.Services, tg.Networks = nil, nil
			tg.Tasks[0].Driver, tg.Tasks[0].Config, tg.Tasks[0].Services = "mock_driver", map[string]any{"run_for": "1ms"}, nil
			if err := client.addAlloc(alloc, "", nil); err != nil {
				t.Error(err)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(40 * time.Second):
		locked := client.allocLock.TryRLock()
		must.True(t, locked, must.Sprintf("the client hangs at allocation %d", n))
	}
}

// A job changes while its client is disconnected. When the client comes back, the running task
// gets the new values.
func TestClient_UpdateInPlace_AfterReconnect(t *testing.T) {
	for name, tc := range map[string]struct {
		job       *structs.Job
		updatedBy bool // the allocation got the new version while its client was away
	}{
		"service, updated while away": {mock.Job(), true},
		"system, not yet updated":     {mock.SystemJob(), false},
	} {
		t.Run(name, func(t *testing.T) {
			s1, _, cleanupS1 := testServer(t, nil)
			defer cleanupS1()
			testutil.WaitForLeader(t, s1.RPC)
			c1, cleanupC1 := TestClient(t, func(c *config.Config) { c.RPCHandler = s1 })
			defer func() { _ = cleanupC1() }()
			waitTilNodeReady(c1, t)

			job := tc.job
			job.Constraints = nil
			tg := job.TaskGroups[0]
			tg.Count, tg.Constraints, tg.Networks, tg.Services, tg.Update, job.Update = 1, nil, nil, nil, nil, structs.UpdateStrategy{}
			tg.MaxClientDisconnect = pointer.Of(time.Hour)
			task := tg.Tasks[0]
			task.Driver, task.Config, task.Services, task.Constraints = "mock_driver", map[string]any{"run_for": "100s"}, nil, nil
			task.Resources.CPU, task.Resources.MemoryMB, task.Resources.Networks = 20, 20, nil
			testutil.WaitForRunning(t, s1.RPC, job.Copy())

			state := s1.State()
			allocs, err := state.AllocsByJob(nil, job.Namespace, job.ID, true)
			must.NoError(t, err)
			must.Len(t, 1, allocs)
			stored, _ := state.JobByID(nil, job.Namespace, job.ID)
			after := stored.Copy()
			after.TaskGroups[0].Tasks[0].KillTimeout = 77 * time.Second
			index, _ := state.LatestIndex()
			must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, index+1, nil, after))
			after, _ = state.JobByID(nil, job.Namespace, job.ID)

			unknown := allocs[0].Copy()
			unknown.ClientStatus = structs.AllocClientStatusUnknown
			unknown.AppendState(structs.AllocStateFieldClientStatus, structs.AllocClientStatusUnknown)
			if tc.updatedBy {
				unknown.Job = after
			}
			must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, index+2, []*structs.Allocation{unknown}))
			for range 10 { // the next plan gets a higher index than what the test wrote
				must.NoError(t, s1.RPC("Namespace.UpsertNamespaces", &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{mock.Namespace()},
					WriteRequest: structs.WriteRequest{Region: "global"}}, &structs.GenericResponse{}))
			}

			ar, err := c1.getAllocRunner(unknown.ID)
			must.NoError(t, err)
			var got time.Duration
			for range 100 {
				got = ar.Alloc().Job.TaskGroups[0].Tasks[0].KillTimeout
				if got == 77*time.Second {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			end, _ := state.AllocByID(nil, unknown.ID)
			t.Logf("%s: client has kill_timeout %v, index %d; server: status %s, version %d of %d, index %d, states %v", name, got, ar.Alloc().AllocModifyIndex, end.ClientStatus, end.Job.Version, after.Version, end.AllocModifyIndex, end.AllocStates)
			evals, _ := state.EvalsByJob(nil, job.Namespace, job.ID)
			for _, eval := range evals {
				t.Log(eval.TriggeredBy, eval.Status, eval.CreateIndex)
			}
			must.Eq(t, 77*time.Second, got)
		})
	}
}
