// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// The state machine answers a registration that was not stored with an error, deletes the nodes of
// a batch that are there, and does the same on another server and on a replay of the log.
func TestFSM_NodeWrites_Replay(t *testing.T) {
	ci.Parallel(t)
	a, b, c, bad := mock.Node(), mock.Node(), mock.Node(), mock.Node()
	bad.SecretID = ""
	var logs []*raft.Log
	add := func(kind structs.MessageType, req any) {
		buf, err := structs.Encode(kind, req)
		must.NoError(t, err)
		logs = append(logs, &raft.Log{Index: uint64(len(logs) + 1), Term: 1, Type: raft.LogCommand, Data: buf})
	}
	for _, n := range []*structs.Node{a, b, c, bad} {
		add(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
	}
	add(structs.NodeDeregisterRequestType, &structs.NodeDeregisterRequest{NodeID: a.ID})
	add(structs.NodeDeregisterRequestType, &structs.NodeDeregisterRequest{NodeID: a.ID})
	add(structs.NodeBatchDeregisterRequestType, &structs.NodeBatchDeregisterRequest{NodeIDs: []string{a.ID, b.ID}})

	apply := func(fsm *nomadFSM) (answers, left []string, index uint64) {
		for _, log := range logs {
			answers = append(answers, fmt.Sprint(fsm.Apply(log)))
		}
		iter, err := fsm.State().Nodes(nil)
		must.NoError(t, err)
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			left = append(left, raw.(*structs.Node).ID)
		}
		index, err = fsm.State().Index("nodes")
		must.NoError(t, err)
		return answers, left, index
	}
	answers, left, index := apply(testFSM(t))
	must.StrContains(t, answers[3], "node insert failed")
	must.Eq(t, []string{"<nil>", "<nil>", "<nil>"}, answers[4:])
	must.Eq(t, []string{c.ID}, left)
	must.Eq(t, uint64(len(logs)), index)

	again, leftAgain, indexAgain := apply(testFSM(t))
	must.Eq(t, answers, again)
	must.Eq(t, left, leftAgain)
	must.Eq(t, index, indexAgain)
}

// A client whose node cannot be stored is told so, and gets no heartbeat.
func TestClientEndpoint_Register_NotStored(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	node := mock.Node()
	node.SecretID = "not a UUID"
	var resp structs.NodeUpdateResponse
	err := s1.RPC("Node.Register", &structs.NodeRegisterRequest{Node: node, WriteRequest: structs.WriteRequest{Region: "global"}}, &resp)
	must.ErrorContains(t, err, "node insert failed")
	must.Zero(t, resp.HeartbeatTTL)
	_, ok := heartbeatTimerOf(s1, node.ID)
	must.False(t, ok)
}

// A node that somebody purged since the garbage collection listed it does not keep the others.
func TestCoreScheduler_NodeGC_PurgedMeanwhile(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	resetTimeTable(s1.fsm.timetable, 1)
	store := s1.fsm.State()

	var ids []string
	for i := range 3 {
		node := mock.Node()
		node.Status = structs.NodeStatusDown
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000+uint64(i), node))
		ids = append(ids, node.ID)
	}
	setTimeTable(s1.fsm.TimeTable(), 2000, time.Now().UTC().Add(-s1.config.NodeGCThreshold))
	snap, err := store.Snapshot()
	must.NoError(t, err)

	purge := func(id string) error {
		return s1.RPC("Node.Deregister", &structs.NodeDeregisterRequest{NodeID: id, WriteRequest: structs.WriteRequest{Region: "global"}},
			&structs.NodeUpdateResponse{})
	}
	must.NoError(t, purge(ids[1]))
	must.ErrorContains(t, purge(ids[1]), "node not found") // the user is told

	// The second run has the same old list: all of them are gone.
	for range 2 {
		must.NoError(t, NewCoreScheduler(s1, snap).Process(s1.coreJobEval(structs.CoreJobNodeGC, 2000)))
		for _, id := range ids {
			node, err := store.NodeByID(nil, id)
			must.NoError(t, err)
			must.Nil(t, node)
		}
	}
}

// The evaluations after the deletion of several nodes are those of the nodes that were there.
func TestClientEndpoint_BatchDeregister_Gone(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	store := s1.fsm.State()

	node, alloc := mock.Node(), mock.Alloc()
	alloc.NodeID = node.ID
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	must.NoError(t, store.UpsertJobSummary(1001, mock.JobSummary(alloc.JobID)))
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1002, []*structs.Allocation{alloc}))

	var resp structs.NodeUpdateResponse
	req := &structs.NodeBatchDeregisterRequest{NodeIDs: []string{uuid.Generate(), node.ID}, WriteRequest: structs.WriteRequest{Region: "global"}}
	must.NoError(t, s1.RPC("Node.BatchDeregister", req, &resp))
	got, err := store.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got)
	must.Positive(t, resp.Index)
	must.True(t, len(resp.EvalIDs) > 0 && !slices.Contains(resp.EvalIDs, ""))
}
