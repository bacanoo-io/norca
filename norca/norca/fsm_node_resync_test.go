// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func TestFSM_NodeResync(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)
	fsm.evalBroker.SetEnabled(true)

	node := mock.Node()
	fsmApply(t, fsm, structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node}, 1)
	job := mock.Job()
	must.NoError(t, fsm.State().UpsertJob(structs.MsgTypeTestSetup, 2, nil, job))
	alloc := mock.Alloc()
	alloc.Job, alloc.JobID, alloc.NodeID = job, job.ID, node.ID
	alloc.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, 3, []*structs.Allocation{alloc}))

	eval := mock.Eval()
	eval.JobID, eval.Namespace, eval.NodeID = job.ID, job.Namespace, node.ID
	eval.TriggeredBy = structs.EvalTriggerNodeUpdate
	req := &structs.NodeResyncRequest{
		NodeID: node.ID, Reason: structs.NodeResyncReasonLineage, Lineage: "lineage-a",
		Lost: []string{alloc.ID}, Evals: []*structs.Evaluation{eval},
		NodeEvent: structs.NewNodeEvent().SetMessage(state.NodeResyncEventRequired),
		UpdatedAt: time.Now().UnixNano(),
	}
	fsmApply(t, fsm, structs.NodeResyncRequestType|structs.IgnoreUnknownTypeFlag, req, 10)

	got, err := fsm.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeStatusInit, got.Status)
	must.NotNil(t, got.Resync)
	must.Eq(t, uint64(10), got.Resync.RequestedIndex)
	a, err := fsm.State().AllocByID(nil, alloc.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusLost, a.ClientStatus)
	must.Eq(t, 1, fsm.evalBroker.Stats().TotalReady, must.Sprint("the eval is in the broker"))

	// The completing registration clears the mark.
	again := node.Copy()
	fsmApply(t, fsm, structs.NodeRegisterRequestType,
		&structs.NodeRegisterRequest{Node: again, ResyncCompleted: true}, 11)
	got, err = fsm.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got.Resync)
}

func TestFSM_NodeResyncUnknownNode(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)

	buf, err := structs.Encode(structs.NodeResyncRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.NodeResyncRequest{NodeID: uuid.Generate(), UpdatedAt: 1})
	must.NoError(t, err)
	resp := fsm.Apply(&raft.Log{Index: 5, Term: 1, Type: raft.LogCommand, Data: buf})
	respErr, ok := resp.(error)
	must.True(t, ok, must.Sprint("an error value, not a panic"))
	must.ErrorContains(t, respErr, "not found")
}
