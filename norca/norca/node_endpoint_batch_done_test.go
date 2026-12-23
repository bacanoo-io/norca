// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// The task of a batch allocation ended by itself just before the client killed it. What
// was placed for the allocation would do the work once more, so the job is evaluated when
// the client reports the end. So it is when the client stopped the allocation without the
// servers (stop_after_client_disconnect), and its node never was down: it has to run again. Any
// other end needs no evaluation.
func TestClientEndpoint_UpdateAlloc_WorkDone(t *testing.T) {
	ci.Parallel(t)
	const (
		run, stop, evict = structs.AllocDesiredStatusRun, structs.AllocDesiredStatusStop, structs.AllocDesiredStatusEvict
		running, lost    = structs.AllocClientStatusRunning, structs.AllocClientStatusLost
	)
	for name, tc := range map[string]struct {
		desired, client        string
		service, killed, older bool
		again                  bool // the client reports it a second time
		evals                  int
	}{
		"stopped":             {desired: stop, client: running, evals: 1},
		"preempted":           {desired: evict, client: running, evals: 1},
		"lost":                {desired: stop, client: lost, evals: 1},
		"reported twice":      {desired: stop, client: running, again: true, evals: 1},
		"by the client":       {desired: run, client: running, killed: true, evals: 1},
		"service, the client": {desired: run, client: running, killed: true, service: true, evals: 1},
		"not stopped":         {desired: run, client: running},
		"service, ended":      {desired: run, client: running, service: true},
		"killed":              {desired: stop, client: running, killed: true},
		"a service":           {desired: stop, client: running, service: true},
		"of an older version": {desired: stop, client: running, older: true},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			s1, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
			defer cleanup()
			codec := rpcClient(t, s1)
			testutil.WaitForLeader(t, s1.RPC)

			alloc := mock.BatchAlloc()
			if tc.service {
				alloc = mock.Alloc()
			}
			node, job := mock.Node(), alloc.Job
			job.TaskGroups[0].Count = 1
			alloc.Name = structs.AllocName(job.ID, alloc.TaskGroup, 0)
			state := s1.fsm.State()
			must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 100, node))
			must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 101, nil, job))
			alloc.NodeID, alloc.DesiredStatus, alloc.ClientStatus = node.ID, tc.desired, tc.client
			must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 102, []*structs.Allocation{alloc}))
			if tc.older {
				next := job.Copy()
				next.TaskGroups[0].Tasks[0].Env = map[string]string{"new": "yes"}
				must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 103, nil, next))
			}

			// What a client sends has no job
			up := &structs.Allocation{ID: alloc.ID, NodeID: node.ID, ClientStatus: structs.AllocClientStatusComplete}
			events := []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated)}
			if tc.killed {
				events = append(events, structs.NewTaskEvent(structs.TaskKilled))
			}
			up.TaskStates = map[string]*structs.TaskState{
				job.TaskGroups[0].Tasks[0].Name: {State: structs.TaskStateDead, FinishedAt: time.Now(), Events: events},
			}
			req := &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{up}, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID}}
			var resp structs.GenericResponse
			must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc", req, &resp))
			if tc.again {
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc", req, &resp))
			}

			evals, err := state.EvalsByJob(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.Len(t, tc.evals, evals)
			for _, eval := range evals {
				must.Eq(t, structs.EvalTriggerAllocStop, eval.TriggeredBy)
				must.Eq(t, job.Type, eval.Type)
			}
		})
	}
}
