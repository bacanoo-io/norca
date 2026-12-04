// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// jobRegisterWithDeployment is a Job.Register request as an RPC client could
// send it with a Deployment field, which JobRegisterRequest no longer has:
// the embedded request is inlined on the wire, so the server receives the
// keys of a JobRegisterRequest plus "Deployment".
type jobRegisterWithDeployment struct {
	structs.JobRegisterRequest
	Deployment *structs.Deployment
}

// TestJobEndpoint_Register_NoDeploymentFromCaller checks that Job.Register
// writes no deployment that the caller sends along: a forged copy of an
// existing deployment of another job, marked successful, leaves that
// deployment as it was, and the registered job gets no deployment (the
// scheduler, which creates the deployments, is off).
func TestJobEndpoint_Register_NoDeploymentFromCaller(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0 // nothing else creates a deployment
	})
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)
	state := s1.fsm.State()

	other := mock.Job()
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 1000, nil, other))
	existing := mock.Deployment()
	existing.JobID = other.ID
	existing.Namespace = other.Namespace
	must.NoError(t, state.UpsertDeployment(1001, existing))

	forged := existing.Copy()
	forged.Status = structs.DeploymentStatusSuccessful
	forged.StatusDescription = "forged by the caller"

	job := mock.Job()
	req := &jobRegisterWithDeployment{
		JobRegisterRequest: structs.JobRegisterRequest{
			Job: job,
			WriteRequest: structs.WriteRequest{
				Region:    "global",
				Namespace: job.Namespace,
			},
		},
		Deployment: forged,
	}
	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))
	must.NotEq(t, "", resp.EvalID)

	got, err := state.DeploymentByID(nil, existing.ID)
	must.NoError(t, err)
	must.NotNil(t, got)
	must.Eq(t, existing.Status, got.Status)
	must.Eq(t, existing.StatusDescription, got.StatusDescription)
	must.Eq(t, existing.ModifyIndex, got.ModifyIndex)

	d, err := state.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Nil(t, d)

	eval, err := state.EvalByID(nil, resp.EvalID)
	must.NoError(t, err)
	must.NotNil(t, eval)
	must.Eq(t, "", eval.DeploymentID)
}
