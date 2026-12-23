// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// TestDrainer_NodeGivenBack drains the only node of a job. The drain stops the
// allocation at its deadline though it has no other place, and the job waits. When
// the node takes work again, one new allocation is placed on it and stays: the mark of
// the drain is on the stopped allocation only.
func TestDrainer_NodeGivenBack(t *testing.T) {
	ci.Parallel(t)

	srv, cleanupSrv := TestServer(t, nil)
	defer cleanupSrv()
	codec := rpcClient(t, srv)
	testutil.WaitForLeader(t, srv.RPC)
	store := srv.State()
	write := structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace}

	n1 := mock.Node()
	var nodeResp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.Register",
		&structs.NodeRegisterRequest{Node: n1, WriteRequest: write}, &nodeResp))
	job := mock.Job()
	job.TaskGroups[0].Count = 1
	var regResp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register",
		&structs.JobRegisterRequest{Job: job, WriteRequest: write}, &regResp))
	waitForPlacedAllocs(t, store, n1.ID, 1)
	allocs, err := store.AllocsByNode(nil, n1.ID)
	must.NoError(t, err)
	old := allocs[0].ID

	// evals waits until no evaluation of the job is pending, and as many are
	// blocked as given.
	evals := func(blocked int) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
			list, err := store.EvalsByJob(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			n := 0
			for _, e := range list {
				switch e.Status {
				case structs.EvalStatusPending:
					return false
				case structs.EvalStatusBlocked:
					n++
				}
			}
			return n == blocked
		}), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)))
	}

	var drainResp structs.NodeDrainUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateDrain", &structs.NodeUpdateDrainRequest{
		NodeID:        n1.ID,
		DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Second}},
		WriteRequest:  write,
	}, &drainResp))
	waitForAllocsStop(t, store, n1.ID, nil)
	evals(1)
	stopped, err := store.AllocByID(nil, old)
	must.NoError(t, err)
	must.True(t, stopped.DesiredTransition.ShouldMigrate())
	must.Eq(t, "", stopped.NextAllocation)

	// The node takes work again, and once more after a time out of service.
	set := func(eligibility string) {
		t.Helper()
		var resp structs.NodeEligibilityUpdateResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateEligibility", &structs.NodeUpdateEligibilityRequest{
			NodeID: n1.ID, Eligibility: eligibility, WriteRequest: write}, &resp))
	}
	for _, eligibility := range []string{structs.NodeSchedulingEligible, structs.NodeSchedulingIneligible, structs.NodeSchedulingEligible} {
		set(eligibility)
		evals(0)
		allocs, err = store.AllocsByJob(nil, job.Namespace, job.ID, false)
		must.NoError(t, err)
		must.Len(t, 2, allocs)
		for _, a := range allocs {
			if a.ID != old {
				must.Eq(t, structs.AllocDesiredStatusRun, a.DesiredStatus)
				must.False(t, a.DesiredTransition.ShouldMigrate())
			}
		}
	}
}
