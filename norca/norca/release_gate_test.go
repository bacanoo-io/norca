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
)

// testGatedReleaseJob is a job of a release with the approval gate.
func testGatedReleaseJob(id string) *structs.Job {
	job := testReleaseJob(id)
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	job.Gate = &structs.JobGate{Approval: true}
	return job
}

// succeedDeployment marks a deployment successful, as its allocations
// becoming healthy would, which makes its job version stable.
func succeedDeployment(t *testing.T, s *Server, d *structs.Deployment) {
	t.Helper()
	store := s.fsm.State()
	must.NoError(t, store.UpdateDeploymentStatus(structs.MsgTypeTestSetup, gateNextIndex(t, store),
		&structs.DeploymentStatusUpdateRequest{DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusSuccessful,
			StatusDescription: structs.DeploymentStatusDescriptionSuccessful,
		}}))
}

// A release operation ends at the gate: Deployed, Ready Unknown /
// AwaitingApproval, and the RPC returns. Read afterwards, Ready follows the
// deployment: True once it succeeded. A rejection makes Ready False /
// Rejected, and the drift check reports the release as drifted.
func TestRelease_GateAwaitingApproval(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	job := testGatedReleaseJob("gate-web")
	resp, err := c.apply("default", "gate", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "gate", Version: "1.0.0"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job.Copy()}},
		Wait:      true,
		Timeout:   30 * time.Second,
	})
	must.NoError(t, err)
	rel := resp.Release
	must.Eq(t, structs.ReleasePhaseDeployed, rel.Status.Phase)
	ready := rel.Status.Condition(structs.ReleaseConditionReady)
	must.Eq(t, structs.ReleaseConditionUnknown, ready.Status)
	must.Eq(t, structs.ReleaseReadyAwaitingApproval, ready.Reason)

	stored, err := store.JobByID(nil, "default", "gate-web")
	must.NoError(t, err)
	d := waitDeploymentOf(t, c.srv, stored, stored.Version, (*structs.Deployment).WaitsForApproval)
	must.StrContains(t, ready.Message, d.ID)
	must.StrContains(t, ready.Message, "norca deployment run "+d.ID)

	// Read: still waiting.
	ready = c.get("default", "gate").Status.Condition(structs.ReleaseConditionReady)
	must.Eq(t, structs.ReleaseReadyAwaitingApproval, ready.Reason)

	// Approved and succeeded: a read says Ready, and the drift check
	// records it.
	succeedDeployment(t, c.srv, d)
	ready = c.get("default", "gate").Status.Condition(structs.ReleaseConditionReady)
	must.Eq(t, structs.ReleaseConditionTrue, ready.Status)
	must.Eq(t, structs.ReleaseReadyDeployed, ready.Reason)
	c.drift("default", "gate")
	obj, err := store.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseKind, "default", "gate")
	must.NoError(t, err)
	recorded, err := structs.ReleaseFromObject(obj)
	must.NoError(t, err)
	must.Eq(t, structs.ReleaseReadyDeployed, recorded.Status.Condition(structs.ReleaseConditionReady).Reason)

	// An upgrade waits again; its rejection is Ready False / Rejected and
	// drift.
	next := job.Copy()
	next.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	resp, err = c.apply("default", "gate", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "gate", Version: "1.0.1"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: next}},
		Wait:      true,
		Timeout:   30 * time.Second,
	})
	must.NoError(t, err)
	must.Eq(t, structs.ReleaseReadyAwaitingApproval, resp.Release.Status.Condition(structs.ReleaseConditionReady).Reason)
	stored, err = store.JobByID(nil, "default", "gate-web")
	must.NoError(t, err)
	d1 := waitDeploymentOf(t, c.srv, stored, stored.Version, (*structs.Deployment).WaitsForApproval)

	var fail structs.DeploymentUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Deployment.Fail", &structs.DeploymentFailRequest{
		DeploymentID: d1.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &fail))

	drift := c.drift("default", "gate")
	must.True(t, drift.Drifted)
	rel = c.get("default", "gate")
	ready = rel.Status.Condition(structs.ReleaseConditionReady)
	must.Eq(t, structs.ReleaseConditionFalse, ready.Status)
	must.Eq(t, structs.ReleaseReadyRejected, ready.Reason)
	must.Eq(t, structs.ReleaseConditionTrue, rel.Status.Condition(structs.ReleaseConditionDrifted).Status)
}

// A pack with a gated job and a post-install or post-upgrade hook is
// refused, with a message that names both; so is one whose job has no gate
// but runs gated in the cluster, as removing the gate waits for approval.
func TestRelease_GatePostHookRefused(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	hook := func(phase string) *structs.ReleaseResource {
		h := mock.BatchJob()
		h.ID, h.Name, h.Namespace = "gate-hook", "gate-hook", ""
		h.Meta = map[string]string{structs.ReleaseMetaHook: phase}
		return &structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: h}
	}
	gated := &structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: testGatedReleaseJob("gate-app")}

	_, err := c.apply("default", "hooked", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "hooked"},
		Resources: []*structs.ReleaseResource{gated, hook(structs.ReleaseHookPostInstall)},
	})
	must.ErrorContains(t, err, `the gated job "gate-app"`)
	must.ErrorContains(t, err, `the post-install hook job "gate-hook"`)

	// A pre hook runs before the gate and is allowed.
	snap, err := c.srv.State().Snapshot()
	must.NoError(t, err)
	must.NoError(t, checkReleaseGate(snap, []*structs.ReleaseResource{gated, hook(structs.ReleaseHookPreInstall)}))

	_, err = c.apply("default", "hooked", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "hooked"},
		Resources: []*structs.ReleaseResource{gated},
	})
	must.NoError(t, err)

	// The upgrade removes the gate and adds a post-upgrade hook: the job
	// in the cluster has the gate, so the upgrade waits for approval too.
	ungated := testGatedReleaseJob("gate-app")
	ungated.Gate = nil
	_, err = c.apply("default", "hooked", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "hooked"},
		Resources: []*structs.ReleaseResource{
			{Type: structs.ReleaseResourceJob, Job: ungated}, hook(structs.ReleaseHookPostUpgrade),
		},
	})
	must.ErrorContains(t, err, `the post-upgrade hook job "gate-hook"`)
}

// Release.Rollback and the restore of a failed atomic operation bring back
// a version that ran: their registration is not gated, because the spec
// equals a stable version.
func TestRelease_GateRollbackAndAtomicRestoreNotGated(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	job := testGatedReleaseJob("gate-a")
	pack := func(j *structs.Job, extra ...*structs.ReleaseResource) []*structs.ReleaseResource {
		return append([]*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: j}}, extra...)
	}
	current := func() *structs.Job {
		j, err := store.JobByID(nil, "default", "gate-a")
		must.NoError(t, err)
		return j
	}

	_, err := c.apply("default", "restore", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "restore"}, Resources: pack(job.Copy())})
	must.NoError(t, err)
	v0 := current()
	must.True(t, v0.Gated)
	d0 := waitDeploymentOf(t, c.srv, v0, v0.Version, (*structs.Deployment).WaitsForApproval)
	var run structs.DeploymentUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Deployment.Run", &structs.DeploymentRunRequest{
		DeploymentID: d0.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &run))
	succeedDeployment(t, c.srv, d0)
	must.True(t, current().Stable)

	changed := job.Copy()
	changed.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	_, err = c.apply("default", "restore", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "restore"}, Resources: pack(changed.Copy())})
	must.NoError(t, err)
	v1 := current()
	must.True(t, v1.Gated)

	// The rollback to revision 1.
	_, err = c.rollback("default", "restore", 1)
	must.NoError(t, err)
	v2 := current()
	must.Eq(t, v1.Version+1, v2.Version)
	must.False(t, v2.Gated)
	must.Eq(t, "/bin/date", v2.TaskGroups[0].Tasks[0].Config["command"])

	// An atomic upgrade that applies the changed job and fails on the next
	// one restores the job: not gated either.
	bad := testReleaseJob("gate-z-bad")
	bad.TaskGroups[0].Tasks[0].Resources.CPU = -5
	_, err = c.apply("default", "restore", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "restore"},
		Resources: pack(changed.Copy(), &structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: bad}),
		Atomic:    pointer.Of(true),
	})
	must.ErrorContains(t, err, "rolled back")
	restored := current()
	must.Eq(t, v2.Version+2, restored.Version, must.Sprint("the changed job was applied, then restored"))
	must.False(t, restored.Gated)
	must.Eq(t, "/bin/date", restored.TaskGroups[0].Tasks[0].Config["command"])
}
