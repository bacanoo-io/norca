// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// What a node reports about an allocation is stored only when the allocation can have
// that status. The other allocations of the request are stored all the same.
func TestStateStore_UpdateAllocsFromClient_Status(t *testing.T) {
	ci.Parallel(t)

	const (
		pending  = structs.AllocClientStatusPending
		running  = structs.AllocClientStatusRunning
		complete = structs.AllocClientStatusComplete
		failed   = structs.AllocClientStatusFailed
		lost     = structs.AllocClientStatusLost
		unknown  = structs.AllocClientStatusUnknown
	)
	for _, tc := range []struct{ stored, reported, want string }{
		{pending, running, running},
		{running, pending, pending},
		{running, complete, complete},
		{running, failed, failed},
		{running, "nonsense", running},
		{running, "", running},
		{running, lost, running},
		{running, unknown, running},

		// An allocation that has ended does not run again. A client that restarts
		// can report it as pending until it has read its state.
		{complete, pending, complete},
		{complete, running, complete},
		{failed, pending, failed},
		{failed, running, failed},
		{complete, failed, failed},
		{failed, complete, complete},

		// back from a disconnect
		{unknown, running, running},
		{unknown, pending, pending},
		{unknown, complete, complete},
		{lost, running, running},
		{lost, complete, complete},
	} {
		t.Run(tc.stored+" to "+tc.reported, func(t *testing.T) {
			s := testStateStore(t)
			alloc, other := mock.Alloc(), mock.Alloc()
			other.Job, other.JobID = alloc.Job, alloc.JobID
			alloc.ClientStatus, alloc.ClientDescription = tc.stored, "stored"
			must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 10, nil, alloc.Job))
			must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 11, []*structs.Allocation{alloc, other}))

			report := &structs.Allocation{ID: alloc.ID, NodeID: alloc.NodeID, ClientStatus: tc.reported, ClientDescription: "reported"}
			otherReport := &structs.Allocation{ID: other.ID, NodeID: other.NodeID, ClientStatus: running}
			must.NoError(t, s.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 12, []*structs.Allocation{report, otherReport}))

			out, err := s.AllocByID(nil, alloc.ID)
			must.NoError(t, err)
			must.Eq(t, tc.want, out.ClientStatus)
			description := "stored"
			if tc.want == tc.reported {
				description = "reported"
			}
			must.Eq(t, description, out.ClientDescription)

			out, err = s.AllocByID(nil, other.ID)
			must.NoError(t, err)
			must.Eq(t, running, out.ClientStatus)
		})
	}
}

// Whether an allocation is a canary is the decision of the scheduler.
func TestStateStore_UpdateAllocsFromClient_DeploymentStatus(t *testing.T) {
	ci.Parallel(t)

	now := time.Now().UTC()
	for _, tc := range []struct {
		name   string
		stored *structs.AllocDeploymentStatus
	}{
		{"first status", nil},
		{"placed by the scheduler", &structs.AllocDeploymentStatus{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStateStore(t)
			alloc := mock.Alloc()
			must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 10, nil, alloc.Job))
			d := mock.Deployment()
			d.JobID = alloc.JobID
			must.NoError(t, s.UpsertDeployment(11, d))
			alloc.DeploymentID, alloc.DeploymentStatus = d.ID, tc.stored
			must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 12, []*structs.Allocation{alloc}))

			must.NoError(t, s.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 13, []*structs.Allocation{{
				ID: alloc.ID, NodeID: alloc.NodeID, ClientStatus: structs.AllocClientStatusRunning,
				DeploymentStatus: &structs.AllocDeploymentStatus{Healthy: pointer.Of(true), Timestamp: now, Canary: true, ModifyIndex: 99},
			}}))

			out, err := s.AllocByID(nil, alloc.ID)
			must.NoError(t, err)
			must.Eq(t, &structs.AllocDeploymentStatus{Healthy: pointer.Of(true), Timestamp: now, ModifyIndex: 13}, out.DeploymentStatus)
			deployment, err := s.DeploymentByID(nil, d.ID)
			must.NoError(t, err)
			must.Eq(t, 1, deployment.TaskGroups["web"].HealthyAllocs)
			must.SliceEmpty(t, deployment.TaskGroups["web"].PlacedCanaries)
		})
	}
}
