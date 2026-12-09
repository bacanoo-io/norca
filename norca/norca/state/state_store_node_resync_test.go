// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// resyncSetup stores a ready node, a job with two running allocations and one
// complete allocation on it, a service registration of the node and an
// evaluation of the job (not stored).
func resyncSetup(t *testing.T, s *StateStore) (*structs.Node, *structs.Job, []*structs.Allocation, *structs.Evaluation) {
	t.Helper()
	node := mock.Node()
	must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, 1, node))

	job := mock.Job()
	must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 2, nil, job))

	var allocs []*structs.Allocation
	for i := range 3 {
		a := mock.Alloc()
		a.Job = job
		a.JobID = job.ID
		a.NodeID = node.ID
		a.ClientStatus = structs.AllocClientStatusRunning
		if i == 2 {
			a.ClientStatus = structs.AllocClientStatusComplete
		}
		allocs = append(allocs, a)
	}
	must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 3, allocs))

	reg := mock.ServiceRegistrations()[0]
	reg.NodeID = node.ID
	must.NoError(t, s.UpsertServiceRegistrations(structs.MsgTypeTestSetup, 4, []*structs.ServiceRegistration{reg}))

	eval := mock.Eval()
	eval.JobID = job.ID
	eval.Namespace = job.Namespace
	eval.TriggeredBy = structs.EvalTriggerNodeUpdate
	eval.NodeID = node.ID
	return node, job, allocs, eval
}

func TestStateStore_NodeResync(t *testing.T) {
	ci.Parallel(t)
	s := testStateStore(t)
	node, job, allocs, eval := resyncSetup(t, s)

	req := &structs.NodeResyncRequest{
		NodeID:    node.ID,
		Reason:    structs.NodeResyncReasonLineage,
		Lineage:   "lineage-a",
		Reported:  structs.StateOrigin{Lineage: "lineage-b", Index: 99, AutoResync: true},
		Lost:      []string{allocs[0].ID, allocs[1].ID, allocs[2].ID, uuid.Generate()},
		Evals:     []*structs.Evaluation{eval},
		NodeEvent: structs.NewNodeEvent().SetSubsystem(structs.NodeEventSubsystemCluster).SetMessage(NodeResyncEventRequired),
		UpdatedAt: time.Unix(500, 0).UnixNano(),
	}
	const index = uint64(100)
	must.NoError(t, s.NodeResync(structs.NodeResyncRequestType, index, req))

	got, err := s.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeStatusInit, got.Status)
	must.Eq(t, int64(500), got.StatusUpdatedAt, must.Sprint("seconds, like every StatusUpdatedAt"))
	must.Eq(t, index, got.ModifyIndex)
	allocsIndex, err := s.Index(TableAllocs)
	must.NoError(t, err)
	must.Eq(t, index, allocsIndex)
	must.NotNil(t, got.Resync)
	must.Eq(t, index, got.Resync.RequestedIndex)
	must.Eq(t, "lineage-a", got.Resync.Lineage)
	must.Eq(t, structs.NodeResyncReasonLineage, got.Resync.Reason)
	must.Eq(t, req.UpdatedAt, got.Resync.RequestedAt)
	must.False(t, got.Resync.Manual)
	must.Eq(t, req.Reported, got.Resync.Reported)
	must.Eq(t, NodeResyncEventRequired, got.Events[len(got.Events)-1].Message)

	for _, a := range allocs[:2] {
		g, err := s.AllocByID(nil, a.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocClientStatusLost, g.ClientStatus)
		must.Eq(t, structs.AllocClientDescResyncLost, g.ClientDescription)
		// Stopped as on a node that went down: lost with desired status run
		// counts as running for a batch job, which then is not replaced.
		must.Eq(t, structs.AllocDesiredStatusStop, g.DesiredStatus)
		must.Eq(t, structs.AllocClientDescResyncLost, g.DesiredDescription)
		must.Eq(t, index, g.AllocModifyIndex)
	}
	done, err := s.AllocByID(nil, allocs[2].ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusComplete, done.ClientStatus)
	must.Eq(t, uint64(3), done.ModifyIndex)

	summary, err := s.JobSummaryByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, 2, summary.Summary["web"].Lost)

	gotEval, err := s.EvalByID(nil, eval.ID)
	must.NoError(t, err)
	must.NotNil(t, gotEval)
	must.Eq(t, index, gotEval.NodeModifyIndex)

	iter, err := s.GetServiceRegistrationsByNodeID(nil, node.ID)
	must.NoError(t, err)
	must.SliceEmpty(t, iter)
}

func TestStateStore_NodeResyncManual(t *testing.T) {
	ci.Parallel(t)
	s := testStateStore(t)
	node, _, allocs, eval := resyncSetup(t, s)

	req := &structs.NodeResyncRequest{
		NodeID:    node.ID,
		Reason:    structs.NodeResyncReasonIndex,
		Lineage:   "lineage-a",
		Manual:    true,
		Lost:      []string{allocs[0].ID},
		Evals:     []*structs.Evaluation{eval},
		NodeEvent: structs.NewNodeEvent().SetSubsystem(structs.NodeEventSubsystemCluster).SetMessage(NodeResyncEventManual),
		UpdatedAt: time.Unix(500, 0).UnixNano(),
	}
	before, err := s.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.NoError(t, s.NodeResync(structs.NodeResyncRequestType, 100, req))

	got, err := s.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, before.Status, got.Status)
	must.Eq(t, before.StatusUpdatedAt, got.StatusUpdatedAt)
	must.NotNil(t, got.Resync)
	must.True(t, got.Resync.Manual)
	must.Eq(t, uint64(100), got.Resync.RequestedIndex)
	must.Eq(t, len(before.Events)+1, len(got.Events))
	must.Eq(t, NodeResyncEventManual, got.Events[len(got.Events)-1].Message)

	g, err := s.AllocByID(nil, allocs[0].ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusRunning, g.ClientStatus)
	must.Eq(t, uint64(3), g.ModifyIndex)
	allocsIndex, err := s.Index(TableAllocs)
	must.NoError(t, err)
	must.Eq(t, uint64(3), allocsIndex, must.Sprint("a manual mark leaves the allocs index"))

	gotEval, err := s.EvalByID(nil, eval.ID)
	must.NoError(t, err)
	must.Nil(t, gotEval, must.Sprint("a manual mark creates no evaluation"))

	iter, err := s.GetServiceRegistrationsByNodeID(nil, node.ID)
	must.NoError(t, err)
	must.SliceLen(t, 1, iter)
}

// A stopped allocation the client still runs is marked lost, one the client
// ended is left, and without a written allocation the allocs index stays.
func TestStateStore_NodeResyncStoppedButRunning(t *testing.T) {
	ci.Parallel(t)
	s := testStateStore(t)
	node, _, allocs, _ := resyncSetup(t, s)

	stopped := allocs[0].Copy()
	stopped.DesiredStatus = structs.AllocDesiredStatusStop
	must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 5, []*structs.Allocation{stopped}))

	// Only the client-ended allocation: nothing written, index unchanged.
	must.NoError(t, s.NodeResync(structs.NodeResyncRequestType, 50, &structs.NodeResyncRequest{
		NodeID: node.ID, Lineage: "l", Lost: []string{allocs[2].ID}, UpdatedAt: time.Now().UnixNano(),
	}))
	idx, err := s.Index(TableAllocs)
	must.NoError(t, err)
	must.Eq(t, uint64(5), idx)

	must.NoError(t, s.NodeResync(structs.NodeResyncRequestType, 100, &structs.NodeResyncRequest{
		NodeID: node.ID, Lineage: "l", Lost: []string{stopped.ID, allocs[2].ID}, UpdatedAt: time.Now().UnixNano(),
	}))
	g, err := s.AllocByID(nil, stopped.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusLost, g.ClientStatus)
	must.Eq(t, structs.AllocDesiredStatusStop, g.DesiredStatus)
	idx, err = s.Index(TableAllocs)
	must.NoError(t, err)
	must.Eq(t, uint64(100), idx)
}

func TestStateStore_UpsertNodeClearsClientResync(t *testing.T) {
	ci.Parallel(t)
	s := testStateStore(t)
	node := mock.Node()
	node.Resync = &structs.NodeResync{Lineage: "forged"}
	must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, 1, node))
	got, err := s.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got.Resync)
}

func TestStateStore_NodeResyncUnknownNode(t *testing.T) {
	ci.Parallel(t)
	s := testStateStore(t)
	err := s.NodeResync(structs.NodeResyncRequestType, 10, &structs.NodeResyncRequest{NodeID: uuid.Generate()})
	must.Error(t, err)
}

func TestStateStore_UpsertNodeKeepsResync(t *testing.T) {
	ci.Parallel(t)
	s := testStateStore(t)
	node := mock.Node()
	must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, 1, node))
	must.NoError(t, s.NodeResync(structs.NodeResyncRequestType, 10, &structs.NodeResyncRequest{
		NodeID: node.ID, Lineage: "l", UpdatedAt: time.Now().UnixNano(), Manual: true,
	}))

	// A plain re-registration keeps the mark.
	again := node.Copy()
	again.Resync = nil
	must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, 11, again))
	got, err := s.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.NotNil(t, got.Resync)
	must.Eq(t, uint64(10), got.Resync.RequestedIndex)

	// The completing registration clears it and records the completion.
	done := node.Copy()
	must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, 12, done, NodeUpsertWithResyncCompleted()))
	got, err = s.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got.Resync)
	must.Eq(t, NodeResyncEventCompleted, got.Events[len(got.Events)-1].Message)
}
