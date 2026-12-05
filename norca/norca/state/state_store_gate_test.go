// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// Review finding M2: a rejection returns the job to its previous version
// only while the job is still at the rejected version; a version registered
// between the read of the rejection and its write stays.
func TestStateStore_GateRejection_NewerVersionStays(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)

	job := mock.Job()
	job.Gate = &structs.JobGate{Approval: true}
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 100, nil, job.Copy()))
	v1 := job.Copy()
	v1.Meta = map[string]string{"v": "1"}
	v1.Gated = true
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 101, nil, v1))
	cur, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)

	d := structs.NewDeployment(cur, 50)
	d.Status = structs.DeploymentStatusPending
	d.Gate = &structs.DeploymentGate{WaitingSince: time.Now().UnixNano()}
	must.NoError(t, store.UpsertDeployment(102, d))

	// The rejection read version 1 and returns to version 0; version 2 is
	// registered before its write.
	target, err := store.JobByIDAndVersion(nil, job.Namespace, job.ID, 0)
	must.NoError(t, err)
	target = target.Copy()
	v2 := v1.Copy()
	v2.Meta = map[string]string{"v": "2"}
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 103, nil, v2))

	applied, err := store.UpdateDeploymentStatusApplied(structs.MsgTypeTestSetup, 104, &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusFailed,
			StatusDescription: structs.DeploymentStatusDescriptionRejected,
			Gate:              &structs.DeploymentGate{WaitingSince: d.Gate.WaitingSince, Decision: structs.DeploymentGateRejected},
		},
		Job: target,
	})
	must.NoError(t, err)
	must.False(t, applied, must.Sprint("the write reports that it did not register the job (re-review finding R4)"))

	out, err := store.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.Eq(t, structs.DeploymentStatusFailed, out.Status)
	after, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(2), after.Version)
	must.Eq(t, "2", after.Meta["v"])
}

// Review finding I1: the approval clears the mark of the version it
// approves, without a new version; a version registered meanwhile is left
// alone.
func TestStateStore_GateApproval_ClearsMark(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)

	job := mock.Job()
	job.Gate = &structs.JobGate{Approval: true}
	job.Gated = true
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 100, nil, job))
	cur, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)

	d := structs.NewDeployment(cur, 50)
	d.Status = structs.DeploymentStatusPending
	d.Gate = &structs.DeploymentGate{WaitingSince: time.Now().UnixNano()}
	must.NoError(t, store.UpsertDeployment(101, d))

	must.NoError(t, store.UpdateDeploymentStatus(structs.MsgTypeTestSetup, 102, &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusRunning,
			Gate: &structs.DeploymentGate{WaitingSince: d.Gate.WaitingSince, Decision: structs.DeploymentGateApproved},
		},
	}))
	after, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.False(t, after.Gated)
	must.Eq(t, cur.Version, after.Version)
	must.Eq(t, cur.JobModifyIndex, after.JobModifyIndex)
	version, err := store.JobByIDAndVersion(nil, job.Namespace, job.ID, cur.Version)
	must.NoError(t, err)
	must.False(t, version.Gated)
}
