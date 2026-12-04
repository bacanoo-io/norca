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

// TestJobEndpoint_Register_NoEvalFromCaller checks that Job.Register writes no
// evaluation that the caller sends along. A periodic job gets no evaluation
// at registration, so before the endpoint cleared the field the caller's
// evaluation reached the FSM unchanged.
func TestJobEndpoint_Register_NoEvalFromCaller(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
	})
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	job := mock.PeriodicJob()
	forged := mock.Eval()
	forged.Namespace = job.Namespace
	forged.JobID = job.ID
	forged.Status = structs.EvalStatusPending
	req := &structs.JobRegisterRequest{
		Job:  job,
		Eval: forged,
		WriteRequest: structs.WriteRequest{
			Region:    "global",
			Namespace: job.Namespace,
		},
	}
	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))
	must.Eq(t, "", resp.EvalID)

	eval, err := s1.fsm.State().EvalByID(nil, forged.ID)
	must.NoError(t, err)
	must.Nil(t, eval)
}

// TestJobEndpoint_Register_NoScalingFromCaller checks that the scaling fields
// of a Job.Register request are not taken from the caller: a registration
// with ScaleGroup and ScalingEvent set is an ordinary new version of the job
// (the FSM would otherwise apply it as a scaling that keeps the version and
// records the caller's scaling event).
func TestJobEndpoint_Register_NoScalingFromCaller(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
	})
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)
	state := s1.fsm.State()

	job := mock.Job()
	req := &structs.JobRegisterRequest{
		Job: job,
		WriteRequest: structs.WriteRequest{
			Region:    "global",
			Namespace: job.Namespace,
		},
	}
	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))

	update := job.Copy()
	update.Meta = map[string]string{"changed": "yes"}
	update.TaskGroups[0].Count = 4
	group := update.TaskGroups[0].Name
	req = &structs.JobRegisterRequest{
		Job:        update,
		ScaleGroup: group,
		ScalingEvent: &structs.ScalingEventRequest{
			Namespace:    job.Namespace,
			JobID:        job.ID,
			TaskGroup:    group,
			ScalingEvent: structs.NewScalingEvent("forged by the caller"),
		},
		WriteRequest: structs.WriteRequest{
			Region:    "global",
			Namespace: job.Namespace,
		},
	}
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))

	stored, err := state.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.NotNil(t, stored)
	must.Eq(t, uint64(1), stored.Version)
	must.Eq(t, "yes", stored.Meta["changed"])
	must.Eq(t, 4, stored.TaskGroups[0].Count)

	events, _, err := state.ScalingEventsByJob(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	for _, list := range events {
		for _, ev := range list {
			must.NotEq(t, "forged by the caller", ev.Message)
		}
	}
}
