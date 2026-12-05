// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"testing"
	"time"

	"github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// gatedTestJob is a service job of one allocation with an update strategy
// and the approval gate.
func gatedTestJob() *structs.Job {
	job := mock.Job()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	job.Gate = &structs.JobGate{Approval: true}
	return job
}

// registerGateJob registers job and returns the stored version.
func registerGateJob(t *testing.T, s *Server, job *structs.Job, token string) *structs.Job {
	t.Helper()
	codec := rpcClient(t, s)
	req := &structs.JobRegisterRequest{
		Job:          job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: token},
	}
	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))
	stored, err := s.fsm.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.NotNil(t, stored)
	return stored
}

// approveAndSucceed approves the deployment of the current version of the
// job, which waits for approval, and lets it succeed, which makes the
// version stable.
func approveAndSucceed(t *testing.T, s *Server, job *structs.Job) {
	t.Helper()
	store := s.fsm.State()
	cur, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	d := gatePendingDeployment(t, s, cur)
	var resp structs.DeploymentUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, s), "Deployment.Run", &structs.DeploymentRunRequest{
		DeploymentID: d.ID, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &resp))
	must.NoError(t, store.UpdateDeploymentStatus(structs.MsgTypeTestSetup, gateNextIndex(t, store),
		&structs.DeploymentStatusUpdateRequest{DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusSuccessful,
		}}))
}

// gateNextIndex returns an index after the latest of the store.
func gateNextIndex(t *testing.T, store *state.StateStore) uint64 {
	t.Helper()
	index, err := store.LatestIndex()
	must.NoError(t, err)
	return index + 1
}

// The mark of a gated version: set when the submitted or the stored job has
// the gate, unless the submitted spec equals a stable version; a caller's
// value is ignored; removing the gate is gated, the version after it is not.
func TestJobEndpoint_Register_GateMark(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)

	// A caller's mark on a job without the gate is ignored.
	plain := mock.Job()
	plain.Gated = true
	must.False(t, registerGateJob(t, s, plain, "").Gated)

	job := gatedTestJob()
	v0 := registerGateJob(t, s, job.Copy(), "")
	must.Eq(t, uint64(0), v0.Version)
	must.True(t, v0.Gated)

	// A changed version is gated; version 0 is approved and succeeds first.
	approveAndSucceed(t, s, job)
	v1spec := job.Copy()
	v1spec.Meta = map[string]string{"change": "1"}
	v1 := registerGateJob(t, s, v1spec.Copy(), "")
	must.Eq(t, uint64(1), v1.Version)
	must.True(t, v1.Gated)

	// The spec of the stable version 0 again: not gated (a release
	// rollback, an atomic restore, a heal).
	v2 := registerGateJob(t, s, job.Copy(), "")
	must.Eq(t, uint64(2), v2.Version)
	must.False(t, v2.Gated)

	// The spec of version 1, which never became stable (as if rejected):
	// gated again.
	v3 := registerGateJob(t, s, v1spec.Copy(), "")
	must.Eq(t, uint64(3), v3.Version)
	must.True(t, v3.Gated)

	// Removing the gate is gated; the version after it is not.
	off := v1spec.Copy()
	off.Gate = nil
	off.Meta = map[string]string{"change": "off"}
	v4 := registerGateJob(t, s, off.Copy(), "")
	must.True(t, v4.Gated)
	must.Nil(t, v4.Gate)
	after := off.Copy()
	after.Meta = map[string]string{"change": "after"}
	v5 := registerGateJob(t, s, after, "")
	must.False(t, v5.Gated)
}

// gatedVersion compares the spec without the token that registered it: a
// restore by another token than the one that registered the stable version
// is not gated.
func TestJobEndpoint_GatedVersion_IgnoresToken(t *testing.T) {
	ci.Parallel(t)
	store := state.TestStateStore(t)
	job := gatedTestJob()
	job.NomadTokenID = "first"
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 100, nil, job))
	must.NoError(t, store.UpdateJobStability(101, job.Namespace, job.ID, 0, true))
	snap, err := store.Snapshot()
	must.NoError(t, err)
	existing, err := snap.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)

	again := job.Copy()
	again.NomadTokenID = "second"
	gated, err := gatedVersion(snap, existing, again)
	must.NoError(t, err)
	must.False(t, gated)

	changed := again.Copy()
	changed.Meta = map[string]string{"x": "y"}
	gated, err = gatedVersion(snap, existing, changed)
	must.NoError(t, err)
	must.True(t, gated)
}

// Job.Revert is not gated, although the version it brings back has the gate
// and never became stable.
func TestJobEndpoint_Revert_NotGated(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)

	job := gatedTestJob()
	must.True(t, registerGateJob(t, s, job.Copy(), "").Gated)
	next := job.Copy()
	next.Meta = map[string]string{"change": "1"}
	must.True(t, registerGateJob(t, s, next, "").Gated)

	req := &structs.JobRevertRequest{
		JobID: job.ID, JobVersion: 0,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}
	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, s), "Job.Revert", req, &resp))
	cur, err := s.fsm.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(2), cur.Version)
	must.True(t, cur.HasApprovalGate())
	must.False(t, cur.Gated)
}

// The gate is refused on a job that creates no deployments.
func TestJobEndpoint_Register_GateValidation(t *testing.T) {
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

	batch := mock.BatchJob()
	batch.Gate = &structs.JobGate{Approval: true}
	must.ErrorContains(t, register(batch), "a batch job creates no deployments to hold")

	noUpdate := gatedTestJob()
	noUpdate.TaskGroups[0].Update = nil
	noUpdate.Update = structs.UpdateStrategy{}
	must.ErrorContains(t, register(noUpdate), "has no update strategy")

	must.NoError(t, register(gatedTestJob()))
}

// Job.Plan says whether the registration would wait for approval.
func TestJobEndpoint_Plan_Gated(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)

	plan := func(job *structs.Job) *structs.JobPlanResponse {
		req := &structs.JobPlanRequest{Job: job, Diff: true,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}
		var resp structs.JobPlanResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Plan", req, &resp))
		return &resp
	}

	job := gatedTestJob()
	must.True(t, plan(job.Copy()).Gated)
	must.False(t, plan(mock.Job()).Gated)

	// The diff shows the gate.
	registerGateJob(t, s, job.Copy(), "")
	off := job.Copy()
	off.Gate = nil
	resp := plan(off)
	must.True(t, resp.Gated, must.Sprint("removing the gate waits for approval"))
	found := false
	for _, o := range resp.Diff.Objects {
		if o.Name == "Gate" && o.Type == structs.DiffTypeDeleted {
			found = true
		}
	}
	must.True(t, found, must.Sprint("the diff shows the removed gate"))
}

// waitGatedDeployment waits for the deployment of the version of the job
// and returns it.
func waitDeploymentOf(t *testing.T, s *Server, job *structs.Job, version uint64, cond func(*structs.Deployment) bool) *structs.Deployment {
	t.Helper()
	var out *structs.Deployment
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		ds, err := s.fsm.State().DeploymentsByJobID(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		for _, d := range ds {
			if d.JobVersion == version && cond(d) {
				out = d
				return true
			}
		}
		return false
	}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	return out
}

// deploymentGateEvent waits on sub for the event of the deployment with the
// decision.
func deploymentGateEvent(t *testing.T, sub *stream.Subscription, id, decision string) *structs.Deployment {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		events, err := sub.Next(ctx)
		must.NoError(t, err)
		for _, e := range events.Events {
			p, ok := e.Payload.(*structs.DeploymentEvent)
			if !ok || p.Deployment == nil || p.Deployment.ID != id {
				continue
			}
			if g := p.Deployment.Gate; g != nil && g.Decision == decision {
				return p.Deployment
			}
		}
	}
}

// The gate on a cluster: a gated job gets a pending deployment and nothing
// is placed; the approval (Deployment.Run, with ACLs) starts it, records
// who and when, and a subscription sees it; a second approval is a no-op;
// pause, resume and promote are refused while the deployment waits, and
// resume does not open the gate; the rejection (Deployment.Fail) returns the
// job to the previous version, and a subscription sees it with who and
// when.
func TestDeploymentEndpoint_Gate(t *testing.T) {
	ci.Parallel(t)
	s, root, cleanup := TestACLServer(t, nil)
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)
	store := s.fsm.State()

	node := mock.Node()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, gateNextIndex(t, store), node))

	submit := mock.CreatePolicyAndToken(t, store, gateNextIndex(t, store), "gate-submit",
		mock.NamespacePolicy(structs.DefaultNamespace, "", []string{acl.NamespaceCapabilitySubmitJob, acl.NamespaceCapabilityReadJob}))
	reader := mock.CreatePolicyAndToken(t, store, gateNextIndex(t, store), "gate-read",
		mock.NamespacePolicy(structs.DefaultNamespace, "", []string{acl.NamespaceCapabilityReadJob}))

	broker, err := store.EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicDeployment: {"*"}},
		Namespace: structs.DefaultNamespace,
		Token:     root.SecretID,
	})
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)

	job := gatedTestJob()
	v0 := registerGateJob(t, s, job.Copy(), root.SecretID)
	d := waitDeploymentOf(t, s, job, v0.Version, (*structs.Deployment).WaitsForApproval)
	allocs, err := store.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	must.Len(t, 0, allocs, must.Sprint("nothing is placed before the approval"))

	write := func(token string) structs.WriteRequest {
		return structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: token}
	}
	var resp structs.DeploymentUpdateResponse

	// Pause, resume and promote are refused; resume does not open the gate.
	err = msgpackrpc.CallWithCodec(codec, "Deployment.Pause", &structs.DeploymentPauseRequest{
		DeploymentID: d.ID, Pause: true, WriteRequest: write(submit.SecretID)}, &resp)
	must.ErrorContains(t, err, "waits for approval")
	err = msgpackrpc.CallWithCodec(codec, "Deployment.Pause", &structs.DeploymentPauseRequest{
		DeploymentID: d.ID, Pause: false, WriteRequest: write(submit.SecretID)}, &resp)
	must.ErrorContains(t, err, "waits for approval")
	err = msgpackrpc.CallWithCodec(codec, "Deployment.Promote", &structs.DeploymentPromoteRequest{
		DeploymentID: d.ID, All: true, WriteRequest: write(submit.SecretID)}, &resp)
	must.ErrorContains(t, err, "waits for approval")
	cur, err := store.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.True(t, cur.WaitsForApproval())

	// The approval needs submit-job.
	err = msgpackrpc.CallWithCodec(codec, "Deployment.Run", &structs.DeploymentRunRequest{
		DeploymentID: d.ID, WriteRequest: write(reader.SecretID)}, &resp)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())

	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Deployment.Run", &structs.DeploymentRunRequest{
		DeploymentID: d.ID, WriteRequest: write(submit.SecretID)}, &resp))
	must.NotEq(t, "", resp.EvalID)
	approved := deploymentGateEvent(t, sub, d.ID, structs.DeploymentGateApproved)
	must.Eq(t, submit.AccessorID, approved.Gate.DecidedBy)
	must.Positive(t, approved.Gate.DecidedAt)
	must.Eq(t, structs.DeploymentStatusRunning, approved.Status)

	// The approved version is placed.
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		allocs, err := store.AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		return len(allocs) == 1 && allocs[0].DeploymentID == d.ID
	}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))

	// A second approval is a no-op.
	var again structs.DeploymentUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Deployment.Run", &structs.DeploymentRunRequest{
		DeploymentID: d.ID, WriteRequest: write(root.SecretID)}, &again))
	must.Eq(t, "", again.EvalID)
	cur, err = store.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.Eq(t, submit.AccessorID, cur.Gate.DecidedBy)

	// The deployment succeeds (no client runs the allocation here).
	must.NoError(t, store.UpdateDeploymentStatus(structs.MsgTypeTestSetup, gateNextIndex(t, store),
		&structs.DeploymentStatusUpdateRequest{DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusSuccessful,
			StatusDescription: structs.DeploymentStatusDescriptionSuccessful,
		}}))

	// A finished deployment is refused.
	err = msgpackrpc.CallWithCodec(codec, "Deployment.Run", &structs.DeploymentRunRequest{
		DeploymentID: d.ID, WriteRequest: write(root.SecretID)}, &resp)
	must.Error(t, err)

	// A new version waits; its rejection returns the job to version 0.
	next := job.Copy()
	next.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	v1 := registerGateJob(t, s, next, root.SecretID)
	must.True(t, v1.Gated)
	d1 := waitDeploymentOf(t, s, job, v1.Version, (*structs.Deployment).WaitsForApproval)
	allocs, err = store.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	for _, a := range allocs {
		must.Eq(t, v0.Version, a.Job.Version, must.Sprint("nothing of the waiting version is placed"))
	}

	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Deployment.Fail", &structs.DeploymentFailRequest{
		DeploymentID: d1.ID, WriteRequest: write(submit.SecretID)}, &resp))
	rejected := deploymentGateEvent(t, sub, d1.ID, structs.DeploymentGateRejected)
	must.Eq(t, submit.AccessorID, rejected.Gate.DecidedBy)
	must.Positive(t, rejected.Gate.DecidedAt)
	must.Eq(t, structs.DeploymentStatusFailed, rejected.Status)
	must.Eq(t, structs.DeploymentStatusDescriptionRejected, rejected.StatusDescription)

	after, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, v1.Version+1, after.Version)
	must.False(t, after.Gated)
	must.Eq(t, "/bin/date", after.TaskGroups[0].Tasks[0].Config["command"])
	must.NotNil(t, resp.RevertedJobVersion)
	must.Eq(t, v0.Version, *resp.RevertedJobVersion, must.Sprint("the version the job returned to, as for an automatic revert"))
}

// A deployment without a gate can't be run.
func TestDeploymentEndpoint_Run_NoGate(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	store := s.fsm.State()

	j := mock.Job()
	d := mock.Deployment()
	d.JobID = j.ID
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 999, nil, j))
	must.NoError(t, store.UpsertDeployment(1000, d))

	var resp structs.DeploymentUpdateResponse
	err := msgpackrpc.CallWithCodec(rpcClient(t, s), "Deployment.Run", &structs.DeploymentRunRequest{
		DeploymentID: d.ID, WriteRequest: structs.WriteRequest{Region: "global"}}, &resp)
	must.ErrorContains(t, err, "has no approval gate")
}

// Scaling is refused while the deployment waits for approval, the
// autoscaler's own scaling up too.
func TestJobEndpoint_Scale_GateWaits(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	store := s.fsm.State()

	job := registerGateJob(t, s, gatedTestJob(), "")
	d := structs.NewDeployment(job, 50)
	d.Status = structs.DeploymentStatusPending
	d.Gate = &structs.DeploymentGate{WaitingSince: time.Now().UnixNano()}
	must.NoError(t, store.UpsertDeployment(gateNextIndex(t, store), d))

	req := &structs.JobScaleRequest{
		JobID:        job.ID,
		Target:       map[string]string{structs.ScalingTargetGroup: job.TaskGroups[0].Name},
		Count:        pointer.Of(int64(2)),
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}
	var resp structs.JobRegisterResponse
	err := msgpackrpc.CallWithCodec(rpcClient(t, s), "Job.Scale", req, &resp)
	must.ErrorContains(t, err, "the deployment waits for approval")

	// The rule itself: no exception for an up_only policy nor for the
	// autoscaler's own scaling.
	tg := job.TaskGroups[0].Copy()
	tg.Scaling = &structs.ScalingPolicy{Min: 1, Max: 5, Enabled: true,
		Policy: map[string]any{"scale_during_deployment": structs.ScaleDuringDeploymentUpOnly}}
	must.True(t, scaleBlockedByDeployment(d, job, tg, 1, 2, true))
	must.True(t, scaleBlockedByDeployment(d, job, tg, 1, 2, false))
}
