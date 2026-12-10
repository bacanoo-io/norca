// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"fmt"
	"net/rpc"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// TestDecideResync checks the rules of the decision: only a settled leader
// decides on an origin of the node itself; a foreign lineage or an index
// above the leader's last index is a mismatch (the lineage wins as the
// reason), an index above the applied one alone is not; an open mark that
// covers the report is answered, anything else is committed; a report
// without a mismatch completes an open mark.
func TestDecideResync(t *testing.T) {
	ci.Parallel(t)

	const cluster = "lineage-of-the-cluster"
	// The leader's FSM lags its log: a follower may have applied and served
	// indexes up to last already.
	const applied = uint64(90)
	const last = uint64(100)
	origin := func(lineage string, index uint64, auto bool) *structs.StateOrigin {
		return &structs.StateOrigin{Lineage: lineage, Index: index, AutoResync: auto}
	}
	open := func(reported *structs.StateOrigin, manual bool) *structs.NodeResync {
		return &structs.NodeResync{Lineage: cluster, RequestedIndex: 90, Reason: "lineage", Manual: manual, Reported: *reported}
	}

	cases := []struct {
		name       string
		settled    bool
		origin     *structs.StateOrigin
		open       *structs.NodeResync
		wantResult resyncOutcome
		wantReason string
	}{
		{name: "not settled foreign lineage", settled: false, origin: origin("other", 0, true), wantResult: resyncNone},
		{name: "not settled open mark no mismatch", settled: false, origin: origin(cluster, 0, true),
			open: open(origin("other", 5, true), false), wantResult: resyncNone},
		{name: "origin nil", settled: true, origin: nil, wantResult: resyncNone},
		{name: "origin nil open mark", settled: true, origin: nil, open: open(origin("other", 5, true), false), wantResult: resyncNone},

		{name: "equal lineage index below", settled: true, origin: origin(cluster, last-1, true), wantResult: resyncNone},
		{name: "equal lineage index equal", settled: true, origin: origin(cluster, last, true), wantResult: resyncNone},
		{name: "equal lineage index above applied not above last", settled: true, origin: origin(cluster, applied+1, true),
			wantResult: resyncNone},
		{name: "equal lineage index above", settled: true, origin: origin(cluster, last+1, true),
			wantResult: resyncCommit, wantReason: structs.NodeResyncReasonIndex},

		{name: "different lineage index below", settled: true, origin: origin("other", last-1, true),
			wantResult: resyncCommit, wantReason: structs.NodeResyncReasonLineage},
		{name: "different lineage index equal", settled: true, origin: origin("other", last, true),
			wantResult: resyncCommit, wantReason: structs.NodeResyncReasonLineage},
		{name: "different lineage index above lineage wins", settled: true, origin: origin("other", last+1, true),
			wantResult: resyncCommit, wantReason: structs.NodeResyncReasonLineage},

		{name: "empty lineage index zero", settled: true, origin: origin("", 0, true), wantResult: resyncNone},
		{name: "empty lineage index below", settled: true, origin: origin("", last-1, true), wantResult: resyncNone},
		{name: "empty lineage index equal", settled: true, origin: origin("", last, true), wantResult: resyncNone},
		{name: "empty lineage index above applied not above last", settled: true, origin: origin("", applied+1, true),
			wantResult: resyncNone},
		{name: "empty lineage index above", settled: true, origin: origin("", last+1, true),
			wantResult: resyncCommit, wantReason: structs.NodeResyncReasonIndex},

		{name: "open mark covering", settled: true, origin: origin("other", 5, true),
			open: open(origin("other", 5, true), false), wantResult: resyncAnswerOpen, wantReason: structs.NodeResyncReasonLineage},
		{name: "open mark covering index reason", settled: true, origin: origin(cluster, last+7, true),
			open: open(origin(cluster, last+7, true), false), wantResult: resyncAnswerOpen, wantReason: structs.NodeResyncReasonIndex},
		{name: "open mark index above applied not above last completes", settled: true, origin: origin(cluster, applied+1, true),
			open: open(origin("other", 5, true), false), wantResult: resyncComplete},
		{name: "open mark not covering", settled: true, origin: origin(cluster, last+1, true),
			open: open(origin("other", 5, true), false), wantResult: resyncCommit, wantReason: structs.NodeResyncReasonIndex},
		{name: "open mark no mismatch completes", settled: true, origin: origin(cluster, 0, true),
			open: open(origin("other", 5, true), false), wantResult: resyncComplete},
		{name: "open manual mark covering", settled: true, origin: origin("other", 5, false),
			open: open(origin("other", 5, false), true), wantResult: resyncAnswerOpen, wantReason: structs.NodeResyncReasonLineage},
		{name: "open manual mark then auto", settled: true, origin: origin("other", 5, true),
			open: open(origin("other", 5, false), true), wantResult: resyncCommit, wantReason: structs.NodeResyncReasonLineage},
		{name: "open manual mark reporting auto is committed", settled: true, origin: origin("other", 5, true),
			open: open(origin("other", 5, true), true), wantResult: resyncCommit, wantReason: structs.NodeResyncReasonLineage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := resyncInput{Settled: tc.settled, AppliedIndex: applied, LastIndex: last, Origin: tc.origin, Open: tc.open}
			if tc.settled {
				in.ClusterLineage = cluster
			}
			got, reason := decideResync(in)
			must.Eq(t, tc.wantResult, got)
			must.Eq(t, tc.wantReason, reason)
		})
	}
}

// TestNodeResync_UpdateStatusCommitsMark checks the mark committed from a
// heartbeat of another cluster history: the reply carries it, the node is
// initializing, its allocations are lost, an evaluation replaces them and
// the event stream shows the mark.
func TestNodeResync_UpdateStatusCommitsMark(t *testing.T) {
	ci.Parallel(t)
	s, codec, lineage := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)
	allocs := resyncRunningAllocs(t, s, node, 2)

	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicNode: {"*"}},
		Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	origin := &structs.StateOrigin{Lineage: "other", AutoResync: true}
	resp := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, origin)
	must.NotNil(t, resp.Resync)
	must.Positive(t, resp.Resync.MarkIndex)
	must.Eq(t, node.ID, resp.Resync.NodeID)
	must.Eq(t, *origin, resp.Resync.Reported)
	must.Eq(t, lineage, resp.Resync.Lineage)
	must.Eq(t, "", resp.Lineage, must.Sprint("the lineage is sent only without a mismatch"))
	must.Positive(t, resp.HeartbeatTTL)

	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeStatusInit, got.Status)
	must.NotNil(t, got.Resync)
	must.Eq(t, resp.Resync.MarkIndex, got.Resync.RequestedIndex)
	must.Eq(t, structs.NodeResyncReasonLineage, got.Resync.Reason)
	must.False(t, got.Resync.Manual)
	last := got.Events[len(got.Events)-1]
	must.Eq(t, structs.NodeEventSubsystemCluster, last.Subsystem)
	must.Eq(t, "2", last.Details["lost"])
	must.Eq(t, "other", last.Details["reported_lineage"])
	must.Eq(t, lineage, last.Details["cluster_lineage"])
	must.MapContainsKey(t, last.Details, "last_index")

	for _, a := range allocs {
		out, err := s.State().AllocByID(nil, a.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocClientStatusLost, out.ClientStatus)
		must.Eq(t, structs.AllocClientDescResyncLost, out.ClientDescription)
	}

	evals, err := s.State().EvalsByJob(nil, allocs[0].Namespace, allocs[0].JobID)
	must.NoError(t, err)
	var nodeEval *structs.Evaluation
	for _, e := range evals {
		if e.NodeID == node.ID && e.TriggeredBy == structs.EvalTriggerNodeUpdate {
			nodeEval = e
		}
	}
	must.NotNil(t, nodeEval, must.Sprint("an evaluation replaces the lost allocations"))
	must.Eq(t, resp.Resync.MarkIndex, nodeEval.NodeModifyIndex)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var seen bool
	for !seen {
		events, err := sub.Next(ctx)
		must.NoError(t, err, must.Sprint("no NodeResyncRequired event"))
		for _, e := range events.Events {
			if e.Type == structs.TypeNodeResyncRequired && e.Key == node.ID {
				seen = true
			}
		}
	}
}

// TestNodeResync_SecondHeartbeatNoSecondCommit checks that the open mark
// answers a repeated report: same mark, nothing written.
func TestNodeResync_SecondHeartbeatNoSecondCommit(t *testing.T) {
	ci.Parallel(t)
	s, codec, _ := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)
	resyncRunningAllocs(t, s, node, 1)

	origin := &structs.StateOrigin{Lineage: "other", Index: 3, AutoResync: true}
	first := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, origin)
	must.NotNil(t, first.Resync)

	nodesIndex, err := s.State().Index("nodes")
	must.NoError(t, err)
	before, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)

	second := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, origin)
	must.NotNil(t, second.Resync)
	must.Eq(t, *first.Resync, *second.Resync)
	must.Positive(t, second.HeartbeatTTL)

	after, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, before.ModifyIndex, after.ModifyIndex)
	nodesIndexAfter, err := s.State().Index("nodes")
	must.NoError(t, err)
	must.Eq(t, nodesIndex, nodesIndexAfter)
}

// TestNodeResync_HeartbeatHoldsInitializing checks that a heartbeat during
// an open mark keeps the node initializing, although its allocations are
// all terminal (lost) now.
func TestNodeResync_HeartbeatHoldsInitializing(t *testing.T) {
	ci.Parallel(t)
	s, codec, _ := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)
	resyncRunningAllocs(t, s, node, 2)

	origin := &structs.StateOrigin{Lineage: "other", AutoResync: true}
	resp := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, origin)
	must.NotNil(t, resp.Resync)

	// The client reports the same origin while it cleans up, and a heartbeat
	// without an origin (an older client, or a caller that is not the node)
	// does not release the node either.
	resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, origin)
	resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, nil)

	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeStatusInit, got.Status)
	must.NotNil(t, got.Resync)
}

// TestNodeResync_RegisterCompletes checks the completion: the registration
// that reports the cluster's lineage at index 0 clears the mark, and the
// next heartbeat makes the node ready.
func TestNodeResync_RegisterCompletes(t *testing.T) {
	ci.Parallel(t)
	s, codec, lineage := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)
	resyncRunningAllocs(t, s, node, 2)

	resp := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady,
		&structs.StateOrigin{Lineage: "other", AutoResync: true})
	must.NotNil(t, resp.Resync)

	adopted := &structs.StateOrigin{Lineage: lineage, Index: 0, AutoResync: true}
	reg := resyncRegister(t, codec, node, adopted)
	must.Nil(t, reg.Resync)
	must.Eq(t, lineage, reg.Lineage)

	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got.Resync)
	must.Eq(t, structs.NodeStatusInit, got.Status)

	hb := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, adopted)
	must.Nil(t, hb.Resync)
	must.Eq(t, lineage, hb.Lineage)
	got, err = s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeStatusReady, got.Status)
}

// TestNodeResync_HeartbeatCompletesAfterUnsettledRegister checks the
// completion through a heartbeat (review I1): the completing registration
// reaches a leader that does not decide (here a pending restore mark), so
// the mark stays; the next heartbeat that reports the completed resync into
// the mark's history clears it, publishes NodeResyncCompleted and makes the
// node ready at once.
func TestNodeResync_HeartbeatCompletesAfterUnsettledRegister(t *testing.T) {
	ci.Parallel(t)
	s, codec, lineage := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)
	resyncRunningAllocs(t, s, node, 2)

	resp := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady,
		&structs.StateOrigin{Lineage: "other", Index: 40, AutoResync: true})
	must.NotNil(t, resp.Resync)

	// The completing registration while the leader does not decide.
	_, _, err := s.raftApply(structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: "restore-in-flight"})
	must.NoError(t, err)
	adopted := &structs.StateOrigin{Lineage: lineage, Index: 0, AutoResync: true}
	reg := resyncRegister(t, codec, node, adopted)
	must.Nil(t, reg.Resync)
	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.NotNil(t, got.Resync, must.Sprint("an unsettled leader does not complete the mark"))
	_, _, err = s.raftApply(structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: "restore-in-flight", Cancel: true})
	must.NoError(t, err)

	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicNode: {node.ID}},
		Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	hb := resyncHeartbeatResynced(t, codec, node.ID, adopted, lineage)
	must.Nil(t, hb.Resync)
	must.Eq(t, lineage, hb.Lineage)
	must.Positive(t, hb.HeartbeatTTL)

	got, err = s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got.Resync)
	must.Eq(t, structs.NodeStatusReady, got.Status)
	must.Eq(t, state.NodeResyncEventCompleted, got.Events[len(got.Events)-1].Message)

	resyncWaitEvent(t, sub, structs.TypeNodeResyncCompleted, node.ID)
}

// TestNodeResync_HeartbeatDuringProcedureKeepsMark checks that no heartbeat
// of a client in the middle of its procedure completes the mark, although
// its origin may have no mismatch already (the cluster's lineage at index 0
// once its allocation state is reset): only the report of a resync completed
// into the mark's history does. A caller's ResyncCompleted is ignored.
func TestNodeResync_HeartbeatDuringProcedureKeepsMark(t *testing.T) {
	ci.Parallel(t)
	s, codec, lineage := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)
	resyncRunningAllocs(t, s, node, 1)

	resp := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady,
		&structs.StateOrigin{Lineage: "other", Index: 40, AutoResync: true})
	must.NotNil(t, resp.Resync)

	inStep := &structs.StateOrigin{Lineage: lineage, Index: 0, AutoResync: true}
	cases := []struct {
		name     string
		resynced string
		forged   bool
	}{
		{name: "no completed resync reported"},
		{name: "a resync into another history", resynced: "other"},
		{name: "the caller sets ResyncCompleted", forged: true},
	}
	for _, tc := range cases {
		req := &structs.NodeUpdateStatusRequest{
			NodeID:          node.ID,
			Status:          structs.NodeStatusReady,
			Origin:          inStep,
			Resynced:        tc.resynced,
			ResyncCompleted: tc.forged,
			WriteRequest:    structs.WriteRequest{Region: "global"},
		}
		var hb structs.NodeUpdateResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateStatus", req, &hb), must.Sprint(tc.name))
		must.Nil(t, hb.Resync, must.Sprint(tc.name))

		got, err := s.State().NodeByID(nil, node.ID)
		must.NoError(t, err)
		must.NotNil(t, got.Resync, must.Sprint(tc.name))
		must.Eq(t, structs.NodeStatusInit, got.Status, must.Sprint(tc.name))
	}
}

// TestNodeResync_HeartbeatCompletesStaleMark checks the B3 case: a heartbeat
// with the origin of before the resync, applied after the completing
// registration (its RPC failed on the client side, so the client did not
// wait for it), commits a new mark; the client's next heartbeat, which
// reports the completed resync, clears it.
func TestNodeResync_HeartbeatCompletesStaleMark(t *testing.T) {
	ci.Parallel(t)
	s, codec, lineage := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)
	resyncRunningAllocs(t, s, node, 1)

	old := &structs.StateOrigin{Lineage: "other", Index: 40, AutoResync: true}
	must.NotNil(t, resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, old).Resync)
	adopted := &structs.StateOrigin{Lineage: lineage, Index: 0, AutoResync: true}
	must.Nil(t, resyncRegister(t, codec, node, adopted).Resync)

	stale := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, old)
	must.NotNil(t, stale.Resync, must.Sprint("the stale heartbeat commits a new mark"))
	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.NotNil(t, got.Resync)
	must.Eq(t, structs.NodeStatusInit, got.Status)

	resyncHeartbeatResynced(t, codec, node.ID, adopted, lineage)
	got, err = s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got.Resync)
	must.Eq(t, structs.NodeStatusReady, got.Status)
}

// TestNodeResync_RegisterUnknownNodeForeignLineage checks a client moved
// from an unrelated cluster: its node is new here, and its registration
// commits a mark with nothing lost.
func TestNodeResync_RegisterUnknownNodeForeignLineage(t *testing.T) {
	ci.Parallel(t)
	s, codec, lineage := resyncTestServer(t, nil)

	node := mock.Node()
	origin := &structs.StateOrigin{Lineage: "other", Index: 5000, AutoResync: true}
	resp := resyncRegister(t, codec, node, origin)
	must.NotNil(t, resp.Resync)
	must.Positive(t, resp.Resync.MarkIndex)
	must.Eq(t, node.ID, resp.Resync.NodeID)
	must.Eq(t, *origin, resp.Resync.Reported)
	must.Eq(t, lineage, resp.Resync.Lineage)
	must.Positive(t, resp.HeartbeatTTL)

	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.NotNil(t, got.Resync)
	must.False(t, got.Resync.Manual)
	must.Eq(t, resp.Resync.MarkIndex, got.Resync.RequestedIndex)
	must.Eq(t, structs.NodeResyncReasonLineage, got.Resync.Reason)
	must.Eq(t, structs.NodeStatusInit, got.Status)
	last := got.Events[len(got.Events)-1]
	must.Eq(t, "0", last.Details["lost"])

	allocs, err := s.State().AllocsByNode(nil, node.ID)
	must.NoError(t, err)
	must.SliceEmpty(t, allocs)
}

// TestNodeResync_RegisterDownNodeSetsHeartbeat checks review M5: the
// registration of a stored down node that commits a full mark makes the
// node initializing, so it gets a heartbeat timer, as any node that is not
// down; without one it would stay initializing with no TTL if the client
// never sent another heartbeat.
func TestNodeResync_RegisterDownNodeSetsHeartbeat(t *testing.T) {
	ci.Parallel(t)
	s, codec, _ := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)
	_, _, err := s.raftApply(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{
		NodeID: node.ID, Status: structs.NodeStatusDown, UpdatedAt: time.Now().Unix(),
	})
	must.NoError(t, err)
	must.NoError(t, s.clearHeartbeatTimer(node.ID))

	resp := resyncRegister(t, codec, node, &structs.StateOrigin{Lineage: "other", Index: 40, AutoResync: true})
	must.NotNil(t, resp.Resync)
	must.Positive(t, resp.HeartbeatTTL)

	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeStatusInit, got.Status)
	s.heartbeatTimersLock.Lock()
	_, ok := s.heartbeatTimers[node.ID]
	s.heartbeatTimersLock.Unlock()
	must.True(t, ok, must.Sprint("the initializing node has a heartbeat timer"))
}

// TestNodeResync_ManualThenAuto checks auto_resync false and then true: one
// manual mark that changes nothing else, no second one for the same report,
// and a full mark once the client resyncs itself.
func TestNodeResync_ManualThenAuto(t *testing.T) {
	ci.Parallel(t)
	s, codec, _ := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)
	allocs := resyncRunningAllocs(t, s, node, 2)

	manual := &structs.StateOrigin{Lineage: "other", Index: 9, AutoResync: false}
	first := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, manual)
	must.NotNil(t, first.Resync)

	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.NotNil(t, got.Resync)
	must.True(t, got.Resync.Manual)
	must.Eq(t, structs.NodeStatusReady, got.Status)
	for _, a := range allocs {
		out, err := s.State().AllocByID(nil, a.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocClientStatusRunning, out.ClientStatus)
	}

	repeat := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, manual)
	must.NotNil(t, repeat.Resync)
	must.Eq(t, first.Resync.MarkIndex, repeat.Resync.MarkIndex)
	again, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, got.ModifyIndex, again.ModifyIndex)

	auto := &structs.StateOrigin{Lineage: "other", Index: 9, AutoResync: true}
	full := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, auto)
	must.NotNil(t, full.Resync)
	must.Greater(t, first.Resync.MarkIndex, full.Resync.MarkIndex)

	got, err = s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.False(t, got.Resync.Manual)
	must.Eq(t, structs.NodeStatusInit, got.Status)
	for _, a := range allocs {
		out, err := s.State().AllocByID(nil, a.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocClientStatusLost, out.ClientStatus)
	}
}

// TestNodeResync_NotSettledNoDecision checks that a pending restore mark
// stops every decision: no mark and no lineage in the reply.
func TestNodeResync_NotSettledNoDecision(t *testing.T) {
	ci.Parallel(t)
	s, codec, _ := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)

	// Through Raft: an FSM apply beside Raft's own races with it.
	_, _, err := s.raftApply(structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: "restore-in-flight"})
	must.NoError(t, err)
	must.NotNil(t, s.fsm.pendingRestoreMark())

	origin := &structs.StateOrigin{Lineage: "other", Index: 1 << 40, AutoResync: true}
	resp := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, origin)
	must.Nil(t, resp.Resync)
	must.Eq(t, "", resp.Lineage)

	reg := resyncRegister(t, codec, node, origin)
	must.Nil(t, reg.Resync)
	must.Eq(t, "", reg.Lineage)

	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got.Resync)

	// Without the restore mark the same report is decided on.
	_, _, err = s.raftApply(structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: "restore-in-flight", Cancel: true})
	must.NoError(t, err)
	must.Nil(t, s.fsm.pendingRestoreMark())
	settled := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, origin)
	must.NotNil(t, settled.Resync)
}

// TestNodeResync_ACLTokenOriginIgnored checks that only the node itself
// reports an origin: an ACL token caller's origin is not decided on.
func TestNodeResync_ACLTokenOriginIgnored(t *testing.T) {
	ci.Parallel(t)
	s, root, cleanup := TestACLServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	resyncWaitSettled(t, s)
	codec := rpcClient(t, s)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)

	origin := &structs.StateOrigin{Lineage: "other", AutoResync: true}
	byToken := &structs.NodeUpdateStatusRequest{
		NodeID: node.ID,
		Status: structs.NodeStatusReady,
		Origin: origin,
		WriteRequest: structs.WriteRequest{
			Region:    "global",
			AuthToken: root.SecretID,
		},
	}
	var resp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateStatus", byToken, &resp))
	must.Nil(t, resp.Resync)
	must.Eq(t, "", resp.Lineage)
	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got.Resync)

	// The same report from the node itself (its secret) is decided on.
	byNode := *byToken
	byNode.AuthToken = node.SecretID
	var nodeResp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateStatus", &byNode, &nodeResp))
	must.NotNil(t, nodeResp.Resync)
}

// TestNodeResync_UpdateAllocDropsLost checks the guard of UpdateAlloc: a
// late update of an allocation the mark made lost does not overwrite it,
// while other updates of the node still go through. The guard holds after
// the resync completed too: the clean client pulls the lost allocations,
// and the runners it builds for them report them complete.
func TestNodeResync_UpdateAllocDropsLost(t *testing.T) {
	ci.Parallel(t)
	s, codec, lineage := resyncTestServer(t, nil)

	node := mock.Node()
	resyncRegister(t, codec, node, nil)
	allocs := resyncRunningAllocs(t, s, node, 1)

	resp := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady,
		&structs.StateOrigin{Lineage: "other", AutoResync: true})
	must.NotNil(t, resp.Resync)

	// Only the lost allocation: nothing is left to write.
	late := allocs[0].Copy()
	late.ClientStatus = structs.AllocClientStatusComplete
	late.ClientDescription = ""
	req := &structs.AllocUpdateRequest{
		Alloc:        []*structs.Allocation{late},
		WriteRequest: structs.WriteRequest{Region: "global"},
	}
	var out structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc", req, &out))

	// With an allocation placed after the mark, that one is written.
	placed := resyncRunningAllocs(t, s, node, 1)[0]
	done := placed.Copy()
	done.ClientStatus = structs.AllocClientStatusComplete
	late2 := late.Copy()
	req = &structs.AllocUpdateRequest{
		Alloc:        []*structs.Allocation{late2, done},
		WriteRequest: structs.WriteRequest{Region: "global"},
	}
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc", req, &out))

	lost, err := s.State().AllocByID(nil, allocs[0].ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusLost, lost.ClientStatus)
	must.Eq(t, structs.AllocClientDescResyncLost, lost.ClientDescription)
	written, err := s.State().AllocByID(nil, placed.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusComplete, written.ClientStatus)

	// After the completing registration the lost allocation stays lost.
	adopted := &structs.StateOrigin{Lineage: lineage, AutoResync: true}
	must.Nil(t, resyncRegister(t, codec, node, adopted).Resync)
	resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, adopted)
	completed, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, completed.Resync)
	must.Eq(t, structs.NodeStatusReady, completed.Status)
	req = &structs.AllocUpdateRequest{
		Alloc:        []*structs.Allocation{late.Copy()},
		WriteRequest: structs.WriteRequest{Region: "global"},
	}
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc", req, &out))
	lost, err = s.State().AllocByID(nil, allocs[0].ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusLost, lost.ClientStatus)
	must.Eq(t, structs.AllocClientDescResyncLost, lost.ClientDescription)
}

// TestNodeResync_BatchAllocReplaced checks that the scheduler replaces a
// batch allocation the mark made lost, as one of a node that went down: a
// batch allocation that is lost but still desired to run would count as
// running and never be replaced.
func TestNodeResync_BatchAllocReplaced(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, nil)
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	resyncWaitSettled(t, s)
	codec := rpcClient(t, s)

	marked := mock.Node()
	resyncRegister(t, codec, marked, nil)

	job := mock.BatchJob()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Tasks[0].Resources.Networks = nil
	var registered structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{
		Job:          job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}, &registered))
	var lost *structs.Allocation
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		allocs, err := s.State().AllocsByJob(nil, job.Namespace, job.ID, false)
		if err != nil || len(allocs) != 1 {
			return false
		}
		lost = allocs[0]
		return true
	}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint("the batch allocation is placed"))
	must.Eq(t, marked.ID, lost.NodeID)

	other := mock.Node()
	resyncRegister(t, codec, other, nil)

	resp := resyncHeartbeat(t, codec, marked.ID, structs.NodeStatusReady,
		&structs.StateOrigin{Lineage: "other", AutoResync: true})
	must.NotNil(t, resp.Resync)

	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		allocs, err := s.State().AllocsByJob(nil, job.Namespace, job.ID, false)
		if err != nil {
			return err
		}
		for _, a := range allocs {
			if a.ID != lost.ID && a.NodeID == other.ID && a.DesiredStatus == structs.AllocDesiredStatusRun {
				return nil
			}
		}
		return fmt.Errorf("no replacement of %s among %d allocations", lost.ID, len(allocs))
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)), must.Sprint("the lost batch allocation is replaced"))

	out, err := s.State().AllocByID(nil, lost.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusLost, out.ClientStatus)
	must.Eq(t, structs.AllocDesiredStatusStop, out.DesiredStatus)
}

// TestNodeResync_FollowerForwardsOnly checks that a follower decides
// nothing: the heartbeat it gets is decided by the leader, once, and the
// same report through another follower is answered from the open mark
// (the C1 regression: no server answers from its own state).
func TestNodeResync_FollowerForwardsOnly(t *testing.T) {
	ci.Parallel(t)

	servers := make([]*Server, 3)
	for i := range servers {
		s, cleanup := TestServer(t, func(c *Config) {
			c.BootstrapExpect = 3
			c.NumSchedulers = 0
		})
		t.Cleanup(cleanup)
		servers[i] = s
	}
	TestJoin(t, servers...)
	for _, s := range servers {
		testutil.WaitForLeader(t, s.RPC)
	}
	var leader *Server
	var followers []*Server
	for _, s := range servers {
		if s.IsLeader() {
			leader = s
		} else {
			followers = append(followers, s)
		}
	}
	must.NotNil(t, leader)
	must.Len(t, 2, followers)
	lineage := resyncWaitSettled(t, leader)

	node := mock.Node()
	resyncRegister(t, rpcClient(t, leader), node, nil)

	origin := &structs.StateOrigin{Lineage: "other", Index: 77, AutoResync: true}
	first := resyncHeartbeat(t, rpcClient(t, followers[0]), node.ID, structs.NodeStatusReady, origin)
	must.NotNil(t, first.Resync)
	must.Positive(t, first.Resync.MarkIndex)
	must.Eq(t, lineage, first.Resync.Lineage)

	marked, err := leader.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.NotNil(t, marked.Resync)
	must.Eq(t, first.Resync.MarkIndex, marked.Resync.RequestedIndex)

	second := resyncHeartbeat(t, rpcClient(t, followers[1]), node.ID, structs.NodeStatusReady, origin)
	must.NotNil(t, second.Resync)
	must.Eq(t, first.Resync.MarkIndex, second.Resync.MarkIndex)

	after, err := leader.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, marked.ModifyIndex, after.ModifyIndex)
	must.Eq(t, first.Resync.MarkIndex, after.Resync.RequestedIndex)
}

// TestNodeResync_SameLineageNoResync checks a client of this history: an
// index at the leader's last index is in step (a follower may have served
// it before the leader applied it), and the reply carries the lineage, as it
// does for a new client.
func TestNodeResync_SameLineageNoResync(t *testing.T) {
	ci.Parallel(t)
	s, codec, lineage := resyncTestServer(t, nil)

	node := mock.Node()
	fresh := resyncRegister(t, codec, node, &structs.StateOrigin{AutoResync: true})
	must.Nil(t, fresh.Resync)
	must.Eq(t, lineage, fresh.Lineage)

	origin := &structs.StateOrigin{Lineage: lineage, Index: s.raft.LastIndex(), AutoResync: true}
	resp := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, origin)
	must.Nil(t, resp.Resync)
	must.Eq(t, lineage, resp.Lineage)

	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got.Resync)
	must.Eq(t, structs.NodeStatusReady, got.Status)
}

// resyncTestServer starts a server without schedulers (the evaluations of
// a mark stay as committed) and waits until it decides.
func resyncTestServer(t *testing.T, cb func(*Config)) (*Server, rpc.ClientCodec, string) {
	t.Helper()
	s, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		if cb != nil {
			cb(c)
		}
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	lineage := resyncWaitSettled(t, s)
	return s, rpcClient(t, s), lineage
}

// resyncWaitSettled waits until the leader s is ready for consistent reads
// and has a cluster lineage, and returns the lineage.
func resyncWaitSettled(t *testing.T, s *Server) string {
	t.Helper()
	var lineage string
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		if !s.isReadyForConsistentReads() {
			return false
		}
		meta, err := s.State().ClusterMetadata(nil)
		if err != nil || meta == nil {
			return false
		}
		lineage = meta.Lineage
		return lineage != ""
	}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	return lineage
}

func resyncRegister(t *testing.T, codec rpc.ClientCodec, node *structs.Node, origin *structs.StateOrigin) *structs.NodeUpdateResponse {
	t.Helper()
	req := &structs.NodeRegisterRequest{
		Node:         node,
		Origin:       origin,
		WriteRequest: structs.WriteRequest{Region: "global"},
	}
	var resp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.Register", req, &resp))
	return &resp
}

func resyncHeartbeat(t *testing.T, codec rpc.ClientCodec, nodeID, status string, origin *structs.StateOrigin) *structs.NodeUpdateResponse {
	t.Helper()
	req := &structs.NodeUpdateStatusRequest{
		NodeID:       nodeID,
		Status:       status,
		Origin:       origin,
		WriteRequest: structs.WriteRequest{Region: "global"},
	}
	var resp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateStatus", req, &resp))
	return &resp
}

// resyncHeartbeatResynced sends a ready heartbeat of the node that reports
// origin and a completed resync into the cluster history resynced.
func resyncHeartbeatResynced(t *testing.T, codec rpc.ClientCodec, nodeID string, origin *structs.StateOrigin, resynced string) *structs.NodeUpdateResponse {
	t.Helper()
	req := &structs.NodeUpdateStatusRequest{
		NodeID:       nodeID,
		Status:       structs.NodeStatusReady,
		Origin:       origin,
		Resynced:     resynced,
		WriteRequest: structs.WriteRequest{Region: "global"},
	}
	var resp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateStatus", req, &resp))
	return &resp
}

// resyncWaitEvent waits until sub delivers an event of type eventType for
// the key.
func resyncWaitEvent(t *testing.T, sub *stream.Subscription, eventType, key string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		events, err := sub.Next(ctx)
		must.NoError(t, err, must.Sprintf("no %s event for %s", eventType, key))
		for _, e := range events.Events {
			if e.Type == eventType && e.Key == key {
				return
			}
		}
	}
}

// resyncRunningAllocs writes n running allocations of a new job on node.
func resyncRunningAllocs(t *testing.T, s *Server, node *structs.Node, n int) []*structs.Allocation {
	t.Helper()
	store := s.fsm.State()
	index, err := store.LatestIndex()
	must.NoError(t, err)
	job := mock.Job()
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, index+1, nil, job))
	allocs := make([]*structs.Allocation, 0, n)
	for range n {
		a := mock.Alloc()
		a.Job = job
		a.JobID = job.ID
		a.Namespace = job.Namespace
		a.NodeID = node.ID
		a.ClientStatus = structs.AllocClientStatusRunning
		allocs = append(allocs, a)
	}
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, index+2, allocs))
	return allocs
}
