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
)

// installGated installs a release of one gated job, waiting or not, and
// returns the stored job.
func installGated(t *testing.T, c *releaseTestClient, name string, wait bool) *structs.Job {
	t.Helper()
	resp, err := c.apply("default", name, &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: name, Version: "1.0.0"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testGatedReleaseJob(name + "-web")}},
		Wait:      wait,
		Timeout:   30 * time.Second,
	})
	must.NoError(t, err)
	ready := resp.Release.Status.Condition(structs.ReleaseConditionReady)
	must.Eq(t, structs.ReleaseConditionUnknown, ready.Status)
	must.Eq(t, structs.ReleaseReadyAwaitingApproval, ready.Reason, must.Sprint(ready.Message))
	job, err := c.srv.State().JobByID(nil, "default", name+"-web")
	must.NoError(t, err)
	return job
}

func readyOf(t *testing.T, c *releaseTestClient, name string) *structs.ReleaseCondition {
	t.Helper()
	return c.get("default", name).Status.Condition(structs.ReleaseConditionReady)
}

// Review finding M9: a release applied without waiting whose job version is
// gated is Unknown / AwaitingApproval, and then follows the deployment.
func TestRelease_GateNotWaited(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	job := installGated(t, c, "nowait", false)
	d := waitDeploymentOf(t, c.srv, job, job.Version, (*structs.Deployment).WaitsForApproval)
	must.Eq(t, structs.ReleaseReadyAwaitingApproval, readyOf(t, c, "nowait").Reason)
	succeedDeployment(t, c.srv, d)
	must.Eq(t, structs.ReleaseReadyDeployed, readyOf(t, c, "nowait").Reason)
}

// Review finding M8: a deployment cancelled by a newer version is
// Superseded, not a failure after the approval.
func TestRelease_GateSuperseded(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	job := installGated(t, c, "super", true)
	d := waitDeploymentOf(t, c.srv, job, job.Version, (*structs.Deployment).WaitsForApproval)

	next := job.Copy()
	next.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	registerGateJob(t, c.srv, next, c.token)
	waitDeploymentOf(t, c.srv, job, job.Version, func(x *structs.Deployment) bool {
		return x.ID == d.ID && x.Status == structs.DeploymentStatusCancelled
	})

	ready := readyOf(t, c, "super")
	must.Eq(t, structs.ReleaseConditionFalse, ready.Status)
	must.Eq(t, structs.ReleaseReadySuperseded, ready.Reason)
	must.StrContains(t, ready.Message, "replaced by a newer version")
}

// Review finding M7: a deployment that is gone does not read as success:
// once the job moved on from the version that waited, it is not ready.
// (A pending deployment is not collected while it waits; a marked version
// without one is TestRelease_GateNothingToHold.)
func TestRelease_GateDeploymentGone(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	job := installGated(t, c, "gone", true)
	waitDeploymentOf(t, c.srv, job, job.Version, (*structs.Deployment).WaitsForApproval)

	// Rejected, then the deployment of the rejection is collected.
	job2 := installGatedUpgrade(t, c, "gone")
	d2 := waitDeploymentOf(t, c.srv, job2, job2.Version, (*structs.Deployment).WaitsForApproval)
	var fail structs.DeploymentUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Deployment.Fail", &structs.DeploymentFailRequest{
		DeploymentID: d2.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &fail))
	must.NoError(t, store.DeleteDeployment(gateNextIndex(t, store), []string{d2.ID}))

	ready := readyOf(t, c, "gone")
	must.Eq(t, structs.ReleaseConditionFalse, ready.Status)
	must.Eq(t, structs.ReleaseReadyDeploymentFailed, ready.Reason)
}

// installGatedUpgrade upgrades the release of installGated with a changed
// job and returns the stored job.
func installGatedUpgrade(t *testing.T, c *releaseTestClient, name string) *structs.Job {
	t.Helper()
	job := testGatedReleaseJob(name + "-web")
	job.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	resp, err := c.apply("default", name, &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: name, Version: "1.0.1"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job}},
		Wait:      true,
		Timeout:   30 * time.Second,
	})
	must.NoError(t, err)
	must.Eq(t, structs.ReleaseReadyAwaitingApproval, resp.Release.Status.Condition(structs.ReleaseConditionReady).Reason)
	stored, err := c.srv.State().JobByID(nil, "default", name+"-web")
	must.NoError(t, err)
	return stored
}

// Review finding M6: a blocking read of a release that waits for approval
// returns when the deployment changes its Ready condition.
func TestRelease_GateBlockingRead(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	job := installGated(t, c, "block", true)
	d := waitDeploymentOf(t, c.srv, job, job.Version, (*structs.Deployment).WaitsForApproval)

	first := &structs.SingleReleaseResponse{}
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Release.GetRelease", &structs.ReleaseSpecificRequest{
		Name: "block", QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: c.token},
	}, first))

	go func() {
		time.Sleep(200 * time.Millisecond)
		succeedDeployment(t, c.srv, d)
	}()
	start := time.Now()
	// A read returns on each write to the job too, and the end of its evaluation is one, which
	// can come after the deployment: then the release waits still, and the next read goes on
	// from there.
	index := first.Index
	var reason string
	for reason = structs.ReleaseReadyAwaitingApproval; reason == structs.ReleaseReadyAwaitingApproval && time.Since(start) < 5*time.Second; {
		var resp structs.SingleReleaseResponse
		must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Release.GetRelease", &structs.ReleaseSpecificRequest{
			Name: "block", QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: c.token,
				MinQueryIndex: index, MaxQueryTime: 10 * time.Second},
		}, &resp))
		must.Greater(t, index, resp.Index, must.Sprint("the blocking read returns on a change"))
		index, reason = resp.Index, resp.Release.Status.Condition(structs.ReleaseConditionReady).Reason
	}
	must.Less(t, 5*time.Second, time.Since(start), must.Sprint("the blocking read returns on the change"))
	must.Eq(t, structs.ReleaseReadyDeployed, reason)
}

// Re-review finding N2: the approval clears the mark of the job, which is
// no drift of the release.
func TestRelease_GateApprovedNoDrift(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	job := installGated(t, c, "nodrift", true)
	d := waitDeploymentOf(t, c.srv, job, job.Version, (*structs.Deployment).WaitsForApproval)
	var run structs.DeploymentUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Deployment.Run", &structs.DeploymentRunRequest{
		DeploymentID: d.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &run))
	succeedDeployment(t, c.srv, d)

	drift := c.drift("default", "nodrift")
	must.False(t, drift.Drifted, must.Sprintf("%v", drift.Resources))
	must.Eq(t, structs.ReleaseReadyDeployed, readyOf(t, c, "nodrift").Reason)
}

// Re-review finding N1: a gated version that holds nothing (count 0,
// nothing running) is not waited for: Ready is True once its evaluation ran,
// and it waits again when a scale up creates the deployment to approve.
func TestRelease_GateNothingToHold(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	job := testGatedReleaseJob("empty-web")
	job.TaskGroups[0].Count = 0
	resp, err := c.apply("default", "empty", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "empty", Version: "1.0.0"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job}},
	})
	must.NoError(t, err)
	must.NotNil(t, resp.Release)

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		ready := readyOf(t, c, "empty")
		return ready.Status == structs.ReleaseConditionTrue && ready.Reason == structs.ReleaseReadyDeployed
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))
	must.StrContains(t, readyOf(t, c, "empty").Message, "nothing waits for approval")

	stored, err := store.JobByID(nil, "default", "empty-web")
	must.NoError(t, err)

	// A node update evaluation of the job is no evaluation of the version
	// that could create the deployment: Ready stays (re-review finding R3).
	nodeEval := mock.Eval()
	nodeEval.Namespace, nodeEval.JobID = "default", stored.ID
	nodeEval.TriggeredBy = structs.EvalTriggerNodeUpdate
	nodeEval.JobModifyIndex = stored.ModifyIndex
	nodeEval.Status = structs.EvalStatusPending
	must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, gateNextIndex(t, store), []*structs.Evaluation{nodeEval}))
	must.Eq(t, structs.ReleaseConditionTrue, readyOf(t, c, "empty").Status)
	var scaled structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Job.Scale", &structs.JobScaleRequest{
		JobID:        stored.ID,
		Target:       map[string]string{structs.ScalingTargetGroup: stored.TaskGroups[0].Name},
		Count:        pointer.Of(int64(1)),
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &scaled))
	waitDeploymentOf(t, c.srv, stored, stored.Version, (*structs.Deployment).WaitsForApproval)
	ready := readyOf(t, c, "empty")
	must.Eq(t, structs.ReleaseConditionUnknown, ready.Status)
	must.Eq(t, structs.ReleaseReadyAwaitingApproval, ready.Reason)
}

// Re-review finding R2: a blocking read of an ordinary release answers with
// the index of the release object: a write to its job does not wake it.
func TestRelease_OrdinaryReadIndex(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	resp, err := c.apply("default", "plain", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "plain"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("plain-web")}},
		Wait:      true,
		Timeout:   30 * time.Second,
	})
	must.NoError(t, err)
	must.Eq(t, structs.ReleaseReadyDeployed, resp.Release.Status.Condition(structs.ReleaseConditionReady).Reason)
	objIndex := resp.Release.ModifyIndex

	read := func() uint64 {
		var out structs.SingleReleaseResponse
		must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Release.GetRelease", &structs.ReleaseSpecificRequest{
			Name: "plain", QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: c.token},
		}, &out))
		return out.Index
	}
	must.Eq(t, objIndex, read())

	// A write to the job of the release (a scaling keeps the version).
	_, err = store.ScaleJob(structs.MsgTypeTestSetup, gateNextIndex(t, store), "default", "plain-web", "web", 2, 0)
	must.NoError(t, err)
	must.Eq(t, objIndex, read(), must.Sprint("an ordinary release keeps the index of its object"))
}
