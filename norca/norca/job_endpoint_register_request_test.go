// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	codec "github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestClearServerOwnedFields starts from a registration with every field
// set and checks, field by field, what clearServerOwnedFields leaves in it:
// once as Job.Register calls it (with the gate) and once as Job.Revert does.
func TestClearServerOwnedFields(t *testing.T) {
	ci.Parallel(t)

	filled := func() *structs.JobRegisterRequest {
		job := mock.Job()
		job.Gated = true
		job.WorkVersions = map[string]uint64{"web": 0}
		job.Stable = true
		job.Version = 1<<64 - 1
		return &structs.JobRegisterRequest{
			Submission:     &structs.JobSubmission{Source: "job {}"},
			Job:            job,
			EnforceIndex:   true,
			JobModifyIndex: 7,
			PreserveCounts: true,
			ResetCounts:    true,
			Rerun:          true,
			PolicyOverride: true,
			ScaleGroup:     job.TaskGroups[0].Name,
			ScalingEvent: &structs.ScalingEventRequest{
				ScalingEvent: structs.NewScalingEvent("set by the caller"),
			},
			DryRunCapacity: true,
			EvalPriority:   70,
			Eval:           mock.Eval(),
		}
	}

	for _, tc := range []struct {
		field         string
		of            func(*structs.JobRegisterRequest) any
		afterRegister any
		afterRevert   any
	}{
		{
			field:         "Eval",
			of:            func(r *structs.JobRegisterRequest) any { return r.Eval },
			afterRegister: (*structs.Evaluation)(nil),
			afterRevert:   (*structs.Evaluation)(nil),
		},
		{
			field:         "ScaleGroup",
			of:            func(r *structs.JobRegisterRequest) any { return r.ScaleGroup },
			afterRegister: "",
			afterRevert:   "",
		},
		{
			field:         "ScalingEvent",
			of:            func(r *structs.JobRegisterRequest) any { return r.ScalingEvent },
			afterRegister: (*structs.ScalingEventRequest)(nil),
			afterRevert:   (*structs.ScalingEventRequest)(nil),
		},
		{
			field:         "Job.Gated",
			of:            func(r *structs.JobRegisterRequest) any { return r.Job.Gated },
			afterRegister: false,
			afterRevert:   false,
		},
		{
			field:         "Job.WorkVersions",
			of:            func(r *structs.JobRegisterRequest) any { return r.Job.WorkVersions },
			afterRegister: map[string]uint64(nil),
			afterRevert:   map[string]uint64(nil),
		},
		{
			field:         "Rerun",
			of:            func(r *structs.JobRegisterRequest) any { return r.Rerun },
			afterRegister: true,
			afterRevert:   true,
		},
		{
			field:         "Job.Stable",
			of:            func(r *structs.JobRegisterRequest) any { return r.Job.Stable },
			afterRegister: false,
			afterRevert:   true,
		},
		{
			field:         "Job.Version",
			of:            func(r *structs.JobRegisterRequest) any { return r.Job.Version },
			afterRegister: uint64(0),
			afterRevert:   uint64(0),
		},
		{
			field:         "Submission.Source",
			of:            func(r *structs.JobRegisterRequest) any { return r.Submission.Source },
			afterRegister: "job {}",
			afterRevert:   "job {}",
		},
		{
			field:         "EnforceIndex",
			of:            func(r *structs.JobRegisterRequest) any { return r.EnforceIndex },
			afterRegister: true,
			afterRevert:   true,
		},
		{
			field:         "JobModifyIndex",
			of:            func(r *structs.JobRegisterRequest) any { return r.JobModifyIndex },
			afterRegister: uint64(7),
			afterRevert:   uint64(7),
		},
		{
			field:         "PreserveCounts",
			of:            func(r *structs.JobRegisterRequest) any { return r.PreserveCounts },
			afterRegister: true,
			afterRevert:   true,
		},
		{
			field:         "ResetCounts",
			of:            func(r *structs.JobRegisterRequest) any { return r.ResetCounts },
			afterRegister: true,
			afterRevert:   true,
		},
		{
			field:         "PolicyOverride",
			of:            func(r *structs.JobRegisterRequest) any { return r.PolicyOverride },
			afterRegister: true,
			afterRevert:   true,
		},
		{
			field:         "DryRunCapacity",
			of:            func(r *structs.JobRegisterRequest) any { return r.DryRunCapacity },
			afterRegister: true,
			afterRevert:   true,
		},
		{
			field:         "EvalPriority",
			of:            func(r *structs.JobRegisterRequest) any { return r.EvalPriority },
			afterRegister: 70,
			afterRevert:   70,
		},
	} {
		t.Run(tc.field, func(t *testing.T) {
			registered := filled()
			clearServerOwnedFields(registered, true)
			must.Eq(t, tc.afterRegister, tc.of(registered), must.Sprint("as Job.Register clears it"))

			reverted := filled()
			clearServerOwnedFields(reverted, false)
			must.Eq(t, tc.afterRevert, tc.of(reverted), must.Sprint("as Job.Revert clears it"))
		})
	}

	t.Run("request without a job", func(t *testing.T) {
		req := filled()
		req.Job = nil
		clearServerOwnedFields(req, true)
		must.Nil(t, req.Job)
		must.Nil(t, req.Eval)
	})
}

// registerWithDeployment is a Job.Register request as an RPC client could
// send it with a Deployment field, which JobRegisterRequest no longer has:
// the embedded request is inlined on the wire, so the server receives the
// keys of a JobRegisterRequest plus "Deployment".
type registerWithDeployment struct {
	structs.JobRegisterRequest
	Deployment *structs.Deployment
}

// decodedByServer encodes v as an RPC client encodes a request and decodes it
// into the argument of Job.Register, both with the handle of the server's
// RPC codec (pool.NewServerCodec), so a key the request type lacks is
// dropped as on the wire.
func decodedByServer(t *testing.T, v any) *structs.JobRegisterRequest {
	t.Helper()
	var wire []byte
	must.NoError(t, codec.NewEncoderBytes(&wire, structs.MsgpackHandle).Encode(v))
	var req structs.JobRegisterRequest
	must.NoError(t, codec.NewDecoderBytes(wire, structs.MsgpackHandle).Decode(&req))
	return &req
}

// TestJobEndpoint_Register_ForgedServerFields gives the Job endpoint of a
// running server two registrations, decoded from the form a client puts on
// the wire, in which the fields that only the server may set are forged, and
// reads back what the server stored. The scheduler is off, so nothing but
// the registration writes a deployment, an evaluation or a scaling event.
func TestJobEndpoint_Register_ForgedServerFields(t *testing.T) {
	ci.Parallel(t)

	srv, stop := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(stop)
	waitForStableLeadership(t, []*Server{srv})
	store := srv.State()
	endpoint := NewJobEndpoints(srv, nil)

	// Another job and its deployment, of which the caller forges a
	// successful copy.
	other := mock.Job()
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1000, nil, other))
	theirs := mock.Deployment()
	theirs.JobID = other.ID
	theirs.Namespace = other.Namespace
	must.NoError(t, store.UpsertDeployment(1001, theirs))

	job := mock.Job()
	write := structs.WriteRequest{Region: srv.Region(), Namespace: job.Namespace}
	var first structs.JobRegisterResponse
	must.NoError(t, endpoint.Register(&structs.JobRegisterRequest{
		Job:          job.Copy(),
		WriteRequest: write,
	}, &first))

	// Version 1 of the job, sent as a scaling of its group, with the other
	// job's deployment and an evaluation of the caller.
	update := job.Copy()
	update.Meta = map[string]string{"changed": "yes"}
	update.TaskGroups[0].Count = 4
	group := update.TaskGroups[0].Name
	callerEval := mock.Eval()
	callerEval.Namespace = job.Namespace
	callerEval.JobID = job.ID
	forgedDeployment := theirs.Copy()
	forgedDeployment.Status = structs.DeploymentStatusSuccessful
	forgedDeployment.StatusDescription = "forged by the caller"

	var resp structs.JobRegisterResponse
	must.NoError(t, endpoint.Register(decodedByServer(t, &registerWithDeployment{
		JobRegisterRequest: structs.JobRegisterRequest{
			Job:        update,
			Eval:       callerEval,
			ScaleGroup: group,
			ScalingEvent: &structs.ScalingEventRequest{
				Namespace:    job.Namespace,
				JobID:        job.ID,
				TaskGroup:    group,
				ScalingEvent: structs.NewScalingEvent("forged by the caller"),
			},
			WriteRequest: write,
		},
		Deployment: forgedDeployment,
	}), &resp))

	// An ordinary new version, not a scaling.
	stored, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.NotNil(t, stored)
	must.Eq(t, uint64(1), stored.Version)
	must.Eq(t, "yes", stored.Meta["changed"])
	must.Eq(t, 4, stored.TaskGroups[0].Count)
	events, _, err := store.ScalingEventsByJob(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	for _, list := range events {
		for _, ev := range list {
			must.NotEq(t, "forged by the caller", ev.Message)
		}
	}

	// The other job's deployment as it was, and none for this job.
	got, err := store.DeploymentByID(nil, theirs.ID)
	must.NoError(t, err)
	must.NotNil(t, got)
	must.Eq(t, theirs.Status, got.Status)
	must.Eq(t, theirs.StatusDescription, got.StatusDescription)
	must.Eq(t, theirs.ModifyIndex, got.ModifyIndex)
	latest, err := store.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Nil(t, latest)

	// The evaluation is the server's own and names no deployment.
	must.NotEq(t, "", resp.EvalID)
	eval, err := store.EvalByID(nil, resp.EvalID)
	must.NoError(t, err)
	must.NotNil(t, eval)
	must.Eq(t, "", eval.DeploymentID)
	callerStored, err := store.EvalByID(nil, callerEval.ID)
	must.NoError(t, err)
	must.Nil(t, callerStored)

	// A periodic job gets no evaluation at registration, so an evaluation
	// the caller sends has none to replace it: it must be dropped.
	periodic := mock.PeriodicJob()
	periodicEval := mock.Eval()
	periodicEval.Namespace = periodic.Namespace
	periodicEval.JobID = periodic.ID
	periodicEval.Status = structs.EvalStatusPending
	var presp structs.JobRegisterResponse
	must.NoError(t, endpoint.Register(decodedByServer(t, &structs.JobRegisterRequest{
		Job:          periodic,
		Eval:         periodicEval,
		WriteRequest: structs.WriteRequest{Region: srv.Region(), Namespace: periodic.Namespace},
	}), &presp))
	must.Eq(t, "", presp.EvalID)
	periodicStored, err := store.EvalByID(nil, periodicEval.ID)
	must.NoError(t, err)
	must.Nil(t, periodicStored)
}
