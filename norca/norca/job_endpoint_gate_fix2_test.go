// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// Re-review finding I2: Job.Stable refuses to mark a version stable while it
// waits for approval.
func TestJobEndpoint_Stable_RefusesGatedVersion(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)

	job := gatedTestJob()
	v0 := registerGateJob(t, s, job.Copy(), "")
	next := job.Copy()
	next.Meta = map[string]string{"change": "1"}
	registerGateJob(t, s, next, "")

	stable := func(version uint64, value bool) error {
		var resp structs.JobStabilityResponse
		return msgpackrpc.CallWithCodec(codec, "Job.Stable", &structs.JobStabilityRequest{
			JobID: job.ID, JobVersion: version, Stable: value,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
		}, &resp)
	}
	must.ErrorContains(t, stable(v0.Version, true), "waits for approval")
	must.NoError(t, stable(v0.Version, false))
}

// Re-review finding N6: job plan refuses what job run refuses: a version
// that would wait for approval without an update strategy in every group.
func TestJobEndpoint_Plan_GatedNeedsUpdateStrategy(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)

	job := gatedTestJob()
	registerGateJob(t, s, job.Copy(), "")
	off := job.Copy()
	off.Gate = nil
	off.Update = structs.UpdateStrategy{}
	off.TaskGroups[0].Update = nil
	req := &structs.JobPlanRequest{Job: off, Diff: true,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}
	var resp structs.JobPlanResponse
	err := msgpackrpc.CallWithCodec(rpcClient(t, s), "Job.Plan", req, &resp)
	must.ErrorContains(t, err, "waits for approval")
	must.ErrorContains(t, err, "update strategy")
}

// Re-review finding N1, end to end: a gated service scaled to 0 gets a new
// version at count 0, which has nothing to hold; once its evaluation ran,
// a scale up is allowed, waits for approval, and runs after it.
func TestJobEndpoint_Gate_ScaleFromZero(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, nil)
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)
	store := s.fsm.State()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, gateNextIndex(t, store), mock.Node()))

	// A new image at count 0: the version is marked and holds nothing.
	job := gatedTestJob()
	job.TaskGroups[0].Count = 0
	v0 := registerGateJob(t, s, job, "")
	must.True(t, v0.Gated)

	scale := func(count int64) error {
		var resp structs.JobRegisterResponse
		return msgpackrpc.CallWithCodec(codec, "Job.Scale", &structs.JobScaleRequest{
			JobID:        job.ID,
			Target:       map[string]string{structs.ScalingTargetGroup: job.TaskGroups[0].Name},
			Count:        pointer.Of(count),
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
		}, &resp)
	}
	// Allowed once the first evaluation of the version ran.
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error { return scale(1) }),
		wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))
	cur, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.True(t, cur.Gated, must.Sprint("the scaled version keeps the mark"))

	d := waitDeploymentOf(t, s, cur, cur.Version, (*structs.Deployment).WaitsForApproval)
	allocs, err := store.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	must.Len(t, 0, allocs, must.Sprint("the scale up waits for approval"))
	must.ErrorContains(t, scale(2), "waits for approval", must.Sprint("refused while the deployment waits"))

	var resp structs.DeploymentUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Deployment.Run", &structs.DeploymentRunRequest{
		DeploymentID: d.ID, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &resp))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		allocs, err := store.AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		return len(allocs) == 1
	}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
}

// Re-review finding R3: only the evaluations that can create the gated
// deployment (the registration and the scalings of the version) keep a
// version with nothing to hold from being scaled; a node update evaluation
// does not.
func TestJobEndpoint_Scale_GatedVersionOtherEvals(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	store := s.fsm.State()

	job := gatedTestJob()
	job.TaskGroups[0].Count = 0
	v0 := registerGateJob(t, s, job, "")
	must.True(t, v0.Gated)

	// The registration's evaluation ran; a node update evaluation waits.
	evals, err := store.EvalsByJob(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Len(t, 1, evals)
	done := evals[0].Copy()
	done.Status = structs.EvalStatusComplete
	nodeEval := mock.Eval()
	nodeEval.Namespace, nodeEval.JobID = job.Namespace, job.ID
	nodeEval.TriggeredBy = structs.EvalTriggerNodeUpdate
	nodeEval.JobModifyIndex = v0.ModifyIndex
	nodeEval.Status = structs.EvalStatusPending
	must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, gateNextIndex(t, store), []*structs.Evaluation{done, nodeEval}))

	pending, err := gatedEvalPending(store, v0)
	must.NoError(t, err)
	must.False(t, pending)

	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, s), "Job.Scale", &structs.JobScaleRequest{
		JobID:        job.ID,
		Target:       map[string]string{structs.ScalingTargetGroup: job.TaskGroups[0].Name},
		Count:        pointer.Of(int64(1)),
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}, &resp))
}
