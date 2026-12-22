// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// The client of the only allocation of a job is gone, and may run it for an hour
// more. No evaluation of the job places another one, although there is a node.
func TestServer_StopAfterClientDisconnect_LaterEvals(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	apply := func(msg structs.MessageType, req any) {
		t.Helper()
		resp, _, err := s.raftApply(msg, req)
		must.NoError(t, err)
		if failed, ok := resp.(error); ok {
			must.NoError(t, failed)
		}
	}
	for range 2 {
		apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: mock.Node()})
	}

	job := mock.MinJob()
	job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Hour)
	registered := new(structs.JobRegisterResponse)
	must.NoError(t, s.RPC("Job.Register", &structs.JobRegisterRequest{Job: job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, registered))
	allocsAfter := func(evalID string) []*structs.Allocation {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
			eval, err := s.State().EvalByID(nil, evalID)
			return err == nil && eval != nil && eval.Status == structs.EvalStatusComplete
		}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
		allocs, err := s.State().AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		return allocs
	}
	allocs := allocsAfter(registered.EvalID)
	must.Len(t, 1, allocs)

	apply(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{
		NodeID: allocs[0].NodeID, Status: structs.NodeStatusDown, UpdatedAt: time.Now().Unix()})
	for range 3 {
		evaluated := new(structs.JobRegisterResponse)
		must.NoError(t, s.RPC("Job.Evaluate", &structs.JobEvaluateRequest{JobID: job.ID,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, evaluated))
		allocs = allocsAfter(evaluated.EvalID)
		must.Len(t, 1, allocs)
		must.Eq(t, structs.AllocClientStatusLost, allocs[0].ClientStatus)
	}
}
