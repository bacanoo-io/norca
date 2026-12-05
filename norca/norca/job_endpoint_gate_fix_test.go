// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// gatePendingDeployment stores a deployment of the current version of job
// that waits for approval.
func gatePendingDeployment(t *testing.T, s *Server, job *structs.Job) *structs.Deployment {
	t.Helper()
	store := s.fsm.State()
	d := structs.NewDeployment(job, 50)
	d.Status = structs.DeploymentStatusPending
	d.StatusDescription = structs.DeploymentStatusDescriptionWaitingForApproval
	d.Gate = &structs.DeploymentGate{WaitingSince: time.Now().UnixNano()}
	d.TaskGroups["web"] = &structs.DeploymentState{DesiredTotal: 1}
	must.NoError(t, store.UpsertDeployment(gateNextIndex(t, store), d))
	return d
}

// Review finding I1: the approval consumes the mark of the version, in the
// same write and without a new version, so that the version is not gated
// again once its deployment is collected.
func TestDeploymentEndpoint_GateApprovalClearsMark(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	store := s.fsm.State()

	job := registerGateJob(t, s, gatedTestJob(), "")
	must.True(t, job.Gated)
	d := gatePendingDeployment(t, s, job)

	var resp structs.DeploymentUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, s), "Deployment.Run", &structs.DeploymentRunRequest{
		DeploymentID: d.ID, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &resp))

	cur, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.False(t, cur.Gated)
	must.Eq(t, job.Version, cur.Version)
	must.Eq(t, job.JobModifyIndex, cur.JobModifyIndex)
	version, err := store.JobByIDAndVersion(nil, job.Namespace, job.ID, job.Version)
	must.NoError(t, err)
	must.False(t, version.Gated)
}

// Review finding I2: a version marked stable by hand (Job.Stable) before its
// gate was approved does not exempt its spec, and a caller's Stable on a
// registration is ignored.
func TestJobEndpoint_Register_GateStableBypass(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)

	job := gatedTestJob()
	v0 := registerGateJob(t, s, job.Copy(), "")
	must.True(t, v0.Gated)

	var stable structs.JobStabilityResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Stable", &structs.JobStabilityRequest{
		JobID: job.ID, JobVersion: 0, Stable: true,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}, &stable))

	next := job.Copy()
	next.Meta = map[string]string{"change": "1"}
	must.True(t, registerGateJob(t, s, next, "").Gated)

	// The spec of version 0 again: it was never approved, so it waits.
	again := registerGateJob(t, s, job.Copy(), "")
	must.Eq(t, uint64(2), again.Version)
	must.True(t, again.Gated)

	// A caller's Stable is not stored.
	plain := mock.Job()
	plain.Stable = true
	must.False(t, registerGateJob(t, s, plain, "").Stable)
}

// Review finding I3: a version that waits for approval needs an update
// strategy in every task group, so that it creates a deployment to hold;
// removing the gate together with the update strategy is refused.
func TestJobEndpoint_Register_GatedNeedsUpdateStrategy(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)

	register := func(job *structs.Job) error {
		req := &structs.JobRegisterRequest{Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}
		var resp structs.JobRegisterResponse
		return msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp)
	}

	job := gatedTestJob()
	must.NoError(t, register(job.Copy()))

	off := job.Copy()
	off.Gate = nil
	off.Update = structs.UpdateStrategy{}
	off.TaskGroups[0].Update = nil
	off.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	err := register(off)
	must.ErrorContains(t, err, "waits for approval")
	must.ErrorContains(t, err, "update strategy")

	// A job without a gate, now or before, needs none.
	plain := mock.Job()
	plain.TaskGroups[0].Update = nil
	must.NoError(t, register(plain))

	// The gate needs an update strategy in every group.
	two := gatedTestJob()
	second := two.TaskGroups[0].Copy()
	second.Name = "other"
	second.Update = nil
	two.TaskGroups = append(two.TaskGroups, second)
	must.ErrorContains(t, register(two), "update strategy")
}

// Review finding M1: a decision by a workload identity, which has no ACL
// token, records the identity.
func TestDeploymentEndpoint_GateDeciderIdentity(t *testing.T) {
	ci.Parallel(t)
	s, _, cleanup := TestACLServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	d := &Deployment{srv: s}

	must.Eq(t, "alloc:a1", d.gateDecider(&structs.AuthenticatedIdentity{Claims: &structs.IdentityClaims{AllocationID: "a1"}}))
	must.Eq(t, "acc", d.gateDecider(&structs.AuthenticatedIdentity{ACLToken: &structs.ACLToken{AccessorID: "acc"}}))

	s2, cleanup2 := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup2)
	d2 := &Deployment{srv: s2}
	must.Eq(t, "", d2.gateDecider(&structs.AuthenticatedIdentity{Claims: &structs.IdentityClaims{AllocationID: "a1"}}))
}

// Review finding M12: scaling is refused while the current version waits
// for approval, also before its pending deployment exists.
func TestJobEndpoint_Scale_GatedVersionBeforeDeployment(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)

	job := registerGateJob(t, s, gatedTestJob(), "")
	req := &structs.JobScaleRequest{
		JobID:        job.ID,
		Target:       map[string]string{structs.ScalingTargetGroup: job.TaskGroups[0].Name},
		Count:        pointer.Of(int64(2)),
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}
	var resp structs.JobRegisterResponse
	err := msgpackrpc.CallWithCodec(rpcClient(t, s), "Job.Scale", req, &resp)
	must.ErrorContains(t, err, "waits for approval")
}

// Review finding M14: the registration says whether the version waits for
// approval, also for a version without the block (decision 13).
func TestJobEndpoint_Register_ReplyGated(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)

	register := func(job *structs.Job) *structs.JobRegisterResponse {
		req := &structs.JobRegisterRequest{Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}
		var resp structs.JobRegisterResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))
		return &resp
	}

	job := gatedTestJob()
	must.True(t, register(job.Copy()).Gated)
	off := job.Copy()
	off.Gate = nil
	must.True(t, register(off).Gated, must.Sprint("removing the gate waits too"))
	must.False(t, register(mock.Job()).Gated)
}
