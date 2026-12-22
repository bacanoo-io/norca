// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-msgpack/codec"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/snapshot"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// streamSnapshotRestore restores a snapshot through Operator.SnapshotRestore,
// as norca operator snapshot restore does.
func streamSnapshotRestore(t *testing.T, srv *Server, snap io.Reader) {
	t.Helper()
	resp := streamSnapshotRestoreResponse(t, srv, snap)
	must.Eq(t, "", resp.ErrorMsg)
}

// streamSnapshotRestoreResponse is streamSnapshotRestore that returns the
// response.
func streamSnapshotRestoreResponse(t *testing.T, srv *Server, snap io.Reader) *structs.SnapshotRestoreResponse {
	t.Helper()
	handler, err := srv.StreamingRpcHandler("Operator.SnapshotRestore")
	must.NoError(t, err)

	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	go handler(p2)

	encoder := codec.NewEncoder(p1, structs.MsgpackHandle)
	var req structs.SnapshotRestoreRequest
	req.Region = "global"
	must.NoError(t, encoder.Encode(&req))
	buf := make([]byte, 1024)
	for {
		n, err := snap.Read(buf)
		if n > 0 {
			must.NoError(t, encoder.Encode(&cstructs.StreamErrWrapper{Payload: buf[:n]}))
		}
		if err != nil {
			must.NoError(t, encoder.Encode(&cstructs.StreamErrWrapper{Error: &cstructs.RpcError{Message: err.Error()}}))
			break
		}
	}
	var resp structs.SnapshotRestoreResponse
	must.NoError(t, codec.NewDecoder(p1, structs.MsgpackHandle).Decode(&resp))
	return &resp
}

// TestOperator_SnapshotRestoreClientView: an operator snapshot restore goes
// through the same Raft restore as a full restore and reconciles the
// clients the same way.
func TestOperator_SnapshotRestoreClientView(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, func(c *Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.NumSchedulers = 0
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)

	call := func(method string, args, reply any) error {
		codec := rpcClient(t, srv)
		defer codec.Close()
		return msgpackrpc.CallWithCodec(codec, method, args, reply)
	}
	registerJob := func(job *structs.Job) {
		var resp structs.JobRegisterResponse
		must.NoError(t, call("Job.Register", &structs.JobRegisterRequest{Job: job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &resp))
	}
	rt := newRestoreClientTest(t, srv, call, registerJob)

	first := rt.before()
	snap := takeSnapshot(t, srv)
	defer snap.Close()
	seen := rt.after(first)

	streamSnapshotRestore(t, srv, snap)
	rt.check(seen)
	must.Nil(t, srv.fsm.pendingRestoreMark())
}

// takeSnapshot takes a snapshot of the server. Raft refuses it while its last change of
// the servers is not applied, which is so for a moment after one of them has joined.
func takeSnapshot(t *testing.T, s *Server) *snapshot.Snapshot {
	t.Helper()
	var snap *snapshot.Snapshot
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() (err error) {
		if err = s.raft.Barrier(10 * time.Second).Error(); err == nil {
			snap, err = snapshot.New(s.logger, s.raft)
		}
		return err
	}), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)))
	return snap
}

// TestRestoreReconcile_LeaderChange: when the leadership changes between the
// Raft restore and the reconcile, the new leader applies the reconcile from
// the restore mark and the state of before it kept.
func TestRestoreReconcile_LeaderChange(t *testing.T) {
	ci.Parallel(t)

	ft, cleanup := newFullRestoreTest(t, 2)
	defer cleanup()
	old := ft.srv
	rt := newRestoreClientTest(t, old, ft.call, ft.registerJob)

	first := rt.before()
	snap := takeSnapshot(t, old)
	defer snap.Close()
	seen := rt.after(first)

	// The Raft restore without the re-run of the leader actions: the old
	// leader steps down before it reconciles.
	must.NoError(t, old.restoreRaftArchive("leader-change", snap))
	servers := append([]*Server{old}, ft.followers...)
	for _, s := range servers {
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
			p := s.fsm.pendingRestoreMark()
			return p != nil && p.restoreID == "leader-change" && p.pre != nil
		}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)),
			must.Sprintf("%s keeps the mark and the state of before", s.config.NodeName))
	}
	b, err := old.State().AllocByID(nil, rt.allocB.ID)
	must.NoError(t, err)
	must.Nil(t, b, must.Sprint("not reconciled before the leadership changes"))

	// Writes in the window (review finding Important 1): U's client reports
	// it failed, and W is placed. Both are current and survive the reconcile.
	failedU := rt.allocU.Copy()
	failedU.ClientStatus = structs.AllocClientStatusFailed
	_, _, err = old.raftApply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{
		Alloc: []*structs.Allocation{failedU}, WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(t, err)
	allocW := rt.newAlloc()
	allocW.ClientStatus = structs.AllocClientStatusPending
	rt.plan(allocW)

	// The followers have the window writes, then the leadership moves.
	for _, f := range ft.followers {
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
			w, err := f.State().AllocByID(nil, allocW.ID)
			return err == nil && w != nil
		}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	}
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		if !old.IsLeader() {
			return nil
		}
		return old.raft.LeadershipTransfer().Error()
	}), wait.Timeout(20*time.Second), wait.Gap(200*time.Millisecond)))
	var leader *Server
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		for _, s := range ft.followers {
			if s.IsLeader() {
				leader = s
			}
		}
		return leader != nil
	}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))

	// The new leader reconciled; the old one sees it through Raft.
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		b, err := old.State().AllocByID(nil, rt.allocB.ID)
		return err == nil && b != nil
	}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	rt.checkWindow = func(store *state.StateStore, index uint64) {
		u, err := store.AllocByID(nil, rt.allocU.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocClientStatusFailed, u.ClientStatus)
		w, err := store.AllocByID(nil, allocW.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocDesiredStatusRun, w.DesiredStatus)
		must.Eq(t, structs.AllocClientStatusPending, w.ClientStatus)
		must.Eq(t, index, w.AllocModifyIndex)
	}
	rt.check(seen)
	for _, s := range servers {
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return s.fsm.pendingRestoreMark() == nil }),
			wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	}
}

// fsmApply applies a request to an FSM at an index.
func fsmApply(t *testing.T, fsm *nomadFSM, msgType structs.MessageType, req any, index uint64) {
	t.Helper()
	buf, err := structs.Encode(msgType, req)
	must.NoError(t, err)
	resp := fsm.Apply(&raft.Log{Index: index, Term: 1, Type: raft.LogCommand, Data: buf})
	if err, ok := resp.(error); ok {
		must.NoError(t, err)
	}
}

// fsmPersist persists a snapshot of an FSM.
func fsmPersist(t *testing.T, fsm *nomadFSM) *bytes.Buffer {
	t.Helper()
	snap, err := fsm.Snapshot()
	must.NoError(t, err)
	defer snap.Release()
	buf := bytes.NewBuffer(nil)
	must.NoError(t, snap.Persist(&MockSink{buf, false}))
	return buf
}

func fsmRestore(t *testing.T, fsm *nomadFSM, buf *bytes.Buffer) {
	t.Helper()
	must.NoError(t, fsm.Restore(&MockSink{bytes.NewBuffer(buf.Bytes()), false}))
}

// TestFSM_RestorePendingMark checks the restore mark: a restore that goes
// back keeps the state of before, one that moves forward (a follower that
// catches up) does not, a cancel removes the mark, and so do the reconcile
// and a snapshot taken after the reconcile.
func TestFSM_RestorePendingMark(t *testing.T) {
	ci.Parallel(t)

	register := func(fsm *nomadFSM, index uint64) {
		fsmApply(t, fsm, structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: mock.Node()}, index)
	}
	pending := func(fsm *nomadFSM, id string, index uint64) {
		fsmApply(t, fsm, structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.RestorePendingRequest{RestoreID: id}, index)
	}

	t.Run("a restore that goes back keeps the state of before", func(t *testing.T) {
		fsm := testFSM(t)
		register(fsm, 1000)
		backup := fsmPersist(t, fsm)
		register(fsm, 1050)
		pending(fsm, "r1", 1100)
		fsmRestore(t, fsm, backup)

		p := fsm.pendingRestoreMark()
		must.NotNil(t, p)
		must.Eq(t, "r1", p.restoreID)
		must.Eq(t, uint64(1100), p.prepareIndex)
		must.NotNil(t, p.pre)
		latest, err := p.pre.LatestIndex()
		must.NoError(t, err)
		must.Eq(t, uint64(1050), latest)

		fsmApply(t, fsm, structs.RestoreReconcileRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.RestoreReconcileRequest{RestoreID: "r1", PrepareIndex: 1100}, 2001)
		must.Nil(t, fsm.pendingRestoreMark())
		done, err := fsm.State().Index(state.IndexRestoreReconcile)
		must.NoError(t, err)
		must.Eq(t, uint64(2001), done)
	})

	t.Run("a restore that moves forward keeps no state", func(t *testing.T) {
		ahead := testFSM(t)
		register(ahead, 2000)
		snap := fsmPersist(t, ahead)

		fsm := testFSM(t)
		register(fsm, 500)
		pending(fsm, "r2", 600)
		fsmRestore(t, fsm, snap)
		p := fsm.pendingRestoreMark()
		must.NotNil(t, p)
		must.Nil(t, p.pre)
	})

	t.Run("cancel", func(t *testing.T) {
		fsm := testFSM(t)
		register(fsm, 1000)
		pending(fsm, "r3", 1001)
		fsmApply(t, fsm, structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.RestorePendingRequest{RestoreID: "other", Cancel: true}, 1002)
		must.NotNil(t, fsm.pendingRestoreMark())
		fsmApply(t, fsm, structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.RestorePendingRequest{RestoreID: "r3", Cancel: true}, 1003)
		must.Nil(t, fsm.pendingRestoreMark())
	})

	t.Run("a second restore keeps the state of before the first", func(t *testing.T) {
		// Review finding Minor 5: two restores before the reconcile; the
		// clients saw the state of before the first.
		fsm := testFSM(t)
		register(fsm, 1000)
		backup := fsmPersist(t, fsm)
		register(fsm, 1050)
		pending(fsm, "r1", 1100)
		fsmRestore(t, fsm, backup)
		register(fsm, 1150)
		pending(fsm, "r2", 1200)
		fsmRestore(t, fsm, backup)

		p := fsm.pendingRestoreMark()
		must.NotNil(t, p)
		must.Eq(t, "r2", p.restoreID)
		must.NotNil(t, p.pre)
		latest, err := p.pre.LatestIndex()
		must.NoError(t, err)
		must.Eq(t, uint64(1050), latest)
		must.Eq(t, uint64(1000), p.restoredIndex)
	})

	t.Run("a snapshot of another history with an older reconcile keeps the mark", func(t *testing.T) {
		// Review finding Minor 6: restore-bootstrap of a backup taken after
		// a reconcile of the old cluster, whose index is above the mark of
		// the new cluster.
		old := testFSM(t)
		fsmApply(t, old, structs.ClusterMetadataRequestType, &structs.ClusterMetadata{ClusterID: "old", CreateTime: 1}, 5)
		register(old, 100)
		fsmApply(t, old, structs.RestoreReconcileRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.RestoreReconcileRequest{RestoreID: "old-restore", PrepareIndex: 250}, 300)
		backup := fsmPersist(t, old)

		fsm := testFSM(t)
		register(fsm, 10)
		pending(fsm, "new-restore", 20)
		fsmRestore(t, fsm, backup)
		p := fsm.pendingRestoreMark()
		must.NotNil(t, p, must.Sprint("the reconcile of another restore does not resolve the mark"))
		must.Nil(t, p.pre)
	})

	t.Run("a catch-up snapshot keeps the restored index", func(t *testing.T) {
		// Re-review finding M1: a follower kept the state of before, then
		// installs a newer snapshot of the leader to catch up, which holds
		// writes made after the restore below its latest index.
		fsm := testFSM(t)
		register(fsm, 1000)
		backup := fsmPersist(t, fsm)
		register(fsm, 1050)
		pending(fsm, "r1", 1100)
		fsmRestore(t, fsm, backup)

		ahead := testFSM(t)
		register(ahead, 1000)
		register(ahead, 1300) // a write after the restore, on the leader
		fsmRestore(t, fsm, fsmPersist(t, ahead))

		p := fsm.pendingRestoreMark()
		must.NotNil(t, p)
		must.NotNil(t, p.pre)
		must.Eq(t, uint64(1000), p.restoredIndex)
	})

	t.Run("a snapshot holding a later restore's reconcile removes the mark", func(t *testing.T) {
		// Re-review finding M4: a follower applied the mark of r2 but
		// neither its reconcile nor the mark of r3; it then installs a
		// snapshot of the same cluster that holds the reconcile of r3.
		leader := testFSM(t)
		fsmApply(t, leader, structs.ClusterMetadataRequestType, &structs.ClusterMetadata{ClusterID: "c1", CreateTime: 1}, 5)
		register(leader, 10)
		pending(leader, "r2", 100)
		pending(leader, "r3", 250)
		p := leader.pendingRestoreMark()
		must.Eq(t, []string{"r2"}, p.superseded, must.Sprint("the mark of r3 supersedes the one of r2"))
		fsmApply(t, leader, structs.RestoreReconcileRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.RestoreReconcileRequest{RestoreID: "r3", PrepareIndex: 250, Superseded: p.superseded}, 300)
		snap := fsmPersist(t, leader)

		fsm := testFSM(t)
		fsmApply(t, fsm, structs.ClusterMetadataRequestType, &structs.ClusterMetadata{ClusterID: "c1", CreateTime: 1}, 5)
		register(fsm, 10)
		pending(fsm, "r2", 100)
		fsmRestore(t, fsm, snap)
		must.Nil(t, fsm.pendingRestoreMark())
	})

	t.Run("a shared cluster ID does not resolve the mark of another history", func(t *testing.T) {
		// Re-review 2 finding m1: a cluster bootstrapped from a backup of
		// cluster A keeps A's cluster ID; a later backup of A holds a
		// reconcile of A at an index above the new cluster's mark.
		a := testFSM(t)
		fsmApply(t, a, structs.ClusterMetadataRequestType, &structs.ClusterMetadata{ClusterID: "A", CreateTime: 1}, 5)
		register(a, 10)
		fsmApply(t, a, structs.RestoreReconcileRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.RestoreReconcileRequest{RestoreID: "a-restore", PrepareIndex: 250}, 300)
		laterBackup := fsmPersist(t, a)

		bootstrapped := testFSM(t)
		fsmApply(t, bootstrapped, structs.ClusterMetadataRequestType, &structs.ClusterMetadata{ClusterID: "A", CreateTime: 1}, 5)
		register(bootstrapped, 50)
		pending(bootstrapped, "n-restore", 100)
		fsmRestore(t, bootstrapped, laterBackup)
		p := bootstrapped.pendingRestoreMark()
		must.NotNil(t, p, must.Sprint("the reconcile of A's restore does not resolve the new cluster's mark"))
	})

	t.Run("an empty restore ID resolves nothing", func(t *testing.T) {
		// Lab run 20261205-172445: a mark that lost its restore ID matched
		// the empty restore ID of a state that was never reconciled.
		fsm := testFSM(t)
		fsmApply(t, fsm, structs.ClusterMetadataRequestType, &structs.ClusterMetadata{ClusterID: "c1", CreateTime: 1}, 5)
		register(fsm, 1000)
		backup := fsmPersist(t, fsm)
		register(fsm, 1050)
		pending(fsm, "", 1100)
		fsmRestore(t, fsm, backup)
		p := fsm.pendingRestoreMark()
		must.NotNil(t, p)
		must.NotNil(t, p.pre)
	})

	t.Run("a snapshot taken after the reconcile removes the mark", func(t *testing.T) {
		// A server that replays the mark from its log and then installs a
		// snapshot that already has the reconcile.
		reconciled := testFSM(t)
		fsmApply(t, reconciled, structs.ClusterMetadataRequestType, &structs.ClusterMetadata{ClusterID: "c1", CreateTime: 1}, 5)
		register(reconciled, 1000)
		fsmApply(t, reconciled, structs.RestoreReconcileRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.RestoreReconcileRequest{RestoreID: "r4", PrepareIndex: 1100}, 1200)
		snap := fsmPersist(t, reconciled)

		fsm := testFSM(t)
		register(fsm, 1050)
		register(fsm, 1300)
		pending(fsm, "r4", 1100)
		fsmRestore(t, fsm, snap)
		must.Nil(t, fsm.pendingRestoreMark())
	})
}

// TestBuildRestoreReconcile checks the comparison of the state of before a
// restore with the restored state, and its application by the state store.
func TestBuildRestoreReconcile(t *testing.T) {
	ci.Parallel(t)

	type states struct {
		pre, cur *state.StateStore
		job      *structs.Job
	}
	setup := func(t *testing.T, sameCluster bool) *states {
		s := &states{pre: state.TestStateStore(t), cur: state.TestStateStore(t), job: mock.BatchJob()}
		for i, store := range []*state.StateStore{s.pre, s.cur} {
			id := "cluster-a"
			if i == 1 && !sameCluster {
				id = "cluster-b"
			}
			must.NoError(t, store.ClusterSetMetadata(10, &structs.ClusterMetadata{ClusterID: id, CreateTime: 1}))
			must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 20, nil, s.job.Copy()))
		}
		// The allocations carry the stored job, with its indexes.
		job, err := s.cur.JobByID(nil, s.job.Namespace, s.job.ID)
		must.NoError(t, err)
		s.job = job.Copy()
		return s
	}
	alloc := func(s *states, clientStatus string) *structs.Allocation {
		a := mock.Alloc()
		a.Job = s.job
		a.JobID = s.job.ID
		a.TaskGroup = s.job.TaskGroups[0].Name
		a.ClientStatus = clientStatus
		return a
	}
	upsert := func(t *testing.T, store *state.StateStore, index uint64, allocs ...*structs.Allocation) {
		var copies []*structs.Allocation
		for _, a := range allocs {
			copies = append(copies, a.Copy())
		}
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, index, copies))
	}
	// buildAt builds the reconcile with the restored state at
	// restoredIndex: the writes of cur above it came after the restore.
	buildAt := func(t *testing.T, s *states, restoredIndex uint64) *structs.RestoreReconcileRequest {
		t.Helper()
		pre, err := s.pre.Snapshot()
		must.NoError(t, err)
		cur, err := s.cur.Snapshot()
		must.NoError(t, err)
		req, _, err := buildRestoreReconcile(pre, cur, restoredIndex, time.Unix(100, 0))
		must.NoError(t, err)
		return req
	}
	// buildStats builds it with every write of cur restored, with its counts.
	buildStats := func(t *testing.T, s *states) (*structs.RestoreReconcileRequest, restoreReconcileStats) {
		t.Helper()
		pre, err := s.pre.Snapshot()
		must.NoError(t, err)
		cur, err := s.cur.Snapshot()
		must.NoError(t, err)
		restoredIndex, err := s.cur.LatestIndex()
		must.NoError(t, err)
		req, stats, err := buildRestoreReconcile(pre, cur, restoredIndex, time.Unix(100, 0))
		must.NoError(t, err)
		return req, stats
	}
	// build builds it with every write of cur restored.
	build := func(t *testing.T, s *states) *structs.RestoreReconcileRequest {
		t.Helper()
		restoredIndex, err := s.cur.LatestIndex()
		must.NoError(t, err)
		return buildAt(t, s, restoredIndex)
	}

	t.Run("without the state of before", func(t *testing.T) {
		s := setup(t, true)
		cur, err := s.cur.Snapshot()
		must.NoError(t, err)
		req, _, err := buildRestoreReconcile(nil, cur, 0, time.Now())
		must.NoError(t, err)
		must.True(t, req.Empty())
	})

	t.Run("a batch allocation that completed since keeps its result", func(t *testing.T) {
		s := setup(t, true)
		running := alloc(s, structs.AllocClientStatusRunning)
		upsert(t, s.cur, 30, running)
		done := running.Copy()
		done.ClientStatus = structs.AllocClientStatusComplete
		done.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead}}
		upsert(t, s.pre, 30, running)
		must.NoError(t, s.pre.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 40, []*structs.Allocation{done}))

		req := build(t, s)
		must.SliceEmpty(t, req.Lost)
		must.Len(t, 1, req.ClientUpdates)
		must.Eq(t, structs.AllocClientStatusComplete, req.ClientUpdates[0].ClientStatus)
		must.SliceEmpty(t, req.Evals, must.Sprint("a completed batch allocation is not replaced"))

		must.NoError(t, s.cur.RestoreReconcile(structs.RestoreReconcileRequestType, 50, req))
		got, err := s.cur.AllocByID(nil, running.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocClientStatusComplete, got.ClientStatus)
		must.Eq(t, structs.AllocDesiredStatusRun, got.DesiredStatus)
		must.Eq(t, uint64(50), got.AllocModifyIndex)
		must.MapContainsKey(t, got.TaskStates, "web")
	})

	t.Run("a running allocation gets the client state of before", func(t *testing.T) {
		s := setup(t, true)
		pending := alloc(s, structs.AllocClientStatusPending)
		upsert(t, s.cur, 30, pending)
		upsert(t, s.pre, 30, pending)
		running := pending.Copy()
		running.ClientStatus = structs.AllocClientStatusRunning
		must.NoError(t, s.pre.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 40, []*structs.Allocation{running}))

		req := build(t, s)
		must.Len(t, 1, req.ClientUpdates)
		must.SliceEmpty(t, req.Evals)
		must.NoError(t, s.cur.RestoreReconcile(structs.RestoreReconcileRequestType, 50, req))
		got, err := s.cur.AllocByID(nil, pending.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocClientStatusRunning, got.ClientStatus)
	})

	t.Run("an allocation collected since is replaced in the same cluster only", func(t *testing.T) {
		for _, same := range []bool{true, false} {
			s := setup(t, same)
			collected := alloc(s, structs.AllocClientStatusRunning)
			upsert(t, s.cur, 30, collected)
			// The job still runs another allocation before the restore.
			upsert(t, s.pre, 30, alloc(s, structs.AllocClientStatusRunning))

			req := build(t, s)
			if same {
				must.Eq(t, []string{collected.ID}, req.Lost)
				must.Len(t, 1, req.Evals)
			} else {
				must.SliceEmpty(t, req.Lost)
				must.SliceEmpty(t, req.Evals)
			}
		}
	})

	t.Run("an allocation not in the restored state is written back stopped with its evaluation", func(t *testing.T) {
		s := setup(t, true)
		eval := mock.Eval()
		eval.JobID = s.job.ID
		eval.Status = structs.EvalStatusComplete
		must.NoError(t, s.pre.UpsertEvals(structs.MsgTypeTestSetup, 25, []*structs.Evaluation{eval}))
		newer := alloc(s, structs.AllocClientStatusRunning)
		newer.EvalID = eval.ID
		upsert(t, s.pre, 30, newer)
		ended := alloc(s, structs.AllocClientStatusFailed)
		upsert(t, s.pre, 31, ended)

		req := build(t, s)
		must.Len(t, 1, req.Stopped)
		must.Eq(t, newer.ID, req.Stopped[0].ID)
		must.Len(t, 1, req.StoppedEvals)
		must.Eq(t, structs.EvalStatusCancelled, req.StoppedEvals[0].Status)

		must.NoError(t, s.cur.RestoreReconcile(structs.RestoreReconcileRequestType, 50, req))
		got, err := s.cur.AllocByID(nil, newer.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocDesiredStatusStop, got.DesiredStatus)
		must.Eq(t, uint64(50), got.CreateIndex)
		gotEval, err := s.cur.EvalByID(nil, eval.ID)
		must.NoError(t, err)
		must.Eq(t, structs.EvalStatusCancelled, gotEval.Status)
		gone, err := s.cur.AllocByID(nil, ended.ID)
		must.NoError(t, err)
		must.Nil(t, gone)
	})

	t.Run("writes after the restore are current", func(t *testing.T) {
		// Review finding Important 1: between the Raft restore and the
		// reconcile, a client reports a restored allocation failed and the
		// scheduler places a new one; the reconcile keeps both.
		s := setup(t, true)
		reported := alloc(s, structs.AllocClientStatusRunning)
		upsert(t, s.cur, 30, reported)
		upsert(t, s.pre, 30, reported)
		running := reported.Copy()
		running.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning}}
		must.NoError(t, s.pre.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 40, []*structs.Allocation{running}))
		restoredIndex, err := s.cur.LatestIndex()
		must.NoError(t, err)

		failed := reported.Copy()
		failed.ClientStatus = structs.AllocClientStatusFailed
		must.NoError(t, s.cur.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 60, []*structs.Allocation{failed}))
		placed := alloc(s, structs.AllocClientStatusPending)
		upsert(t, s.cur, 61, placed)

		req := buildAt(t, s, restoredIndex)
		must.SliceEmpty(t, req.ClientUpdates)
		must.SliceEmpty(t, req.Lost)
		must.SliceEmpty(t, req.Evals)
		must.NoError(t, s.cur.RestoreReconcile(structs.RestoreReconcileRequestType, 70, req))
		got, err := s.cur.AllocByID(nil, reported.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocClientStatusFailed, got.ClientStatus)
		got, err = s.cur.AllocByID(nil, placed.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocDesiredStatusRun, got.DesiredStatus)
		must.Eq(t, structs.AllocClientStatusPending, got.ClientStatus)
		must.Eq(t, uint64(70), got.AllocModifyIndex)
	})

	t.Run("service registrations of ended allocations are removed", func(t *testing.T) {
		// Review finding Important 2: a restored registration of an
		// allocation that no longer runs points discovery at a dead address.
		s := setup(t, true)
		lost := alloc(s, structs.AllocClientStatusRunning)
		ended := alloc(s, structs.AllocClientStatusRunning)
		kept := alloc(s, structs.AllocClientStatusRunning)
		upsert(t, s.cur, 30, lost, ended, kept)
		stopped := lost.Copy()
		stopped.DesiredStatus = structs.AllocDesiredStatusStop
		complete := ended.Copy()
		complete.ClientStatus = structs.AllocClientStatusComplete
		upsert(t, s.pre, 30, lost, ended, kept)
		upsert(t, s.pre, 40, stopped)
		must.NoError(t, s.pre.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 41, []*structs.Allocation{complete}))
		newer := alloc(s, structs.AllocClientStatusRunning)
		upsert(t, s.pre, 42, newer)

		reg := func(allocID string) *structs.ServiceRegistration {
			return &structs.ServiceRegistration{
				ID: "_nomad-task-" + allocID, ServiceName: "web", Namespace: "default",
				NodeID: lost.NodeID, JobID: s.job.ID, AllocID: allocID, Address: "10.0.0.1", Port: 8080,
			}
		}
		external := reg("")
		external.ID = "external-db"
		external.External = &structs.ServiceExternal{}
		orphan := uuid.Generate()
		must.NoError(t, s.cur.UpsertServiceRegistrations(structs.MsgTypeTestSetup, 35, []*structs.ServiceRegistration{
			reg(lost.ID), reg(ended.ID), reg(kept.ID), reg(orphan), external,
		}))

		req := build(t, s)
		must.Len(t, 1, req.Stopped)
		// The client of the written-back allocation registered it again
		// before the reconcile.
		must.NoError(t, s.cur.UpsertServiceRegistrations(structs.MsgTypeTestSetup, 45,
			[]*structs.ServiceRegistration{reg(newer.ID)}))
		must.NoError(t, s.cur.RestoreReconcile(structs.RestoreReconcileRequestType, 50, req))

		for id, want := range map[string]bool{
			lost.ID: false, ended.ID: false, orphan: false, newer.ID: false, kept.ID: true,
		} {
			got, err := s.cur.GetServiceRegistrationByID(nil, "default", "_nomad-task-"+id)
			must.NoError(t, err)
			must.Eq(t, want, got != nil, must.Sprintf("registration of %s", id))
		}
		got, err := s.cur.GetServiceRegistrationByID(nil, "default", "external-db")
		must.NoError(t, err)
		must.NotNil(t, got, must.Sprint("an external service is kept"))
		index, err := s.cur.Index(state.TableServiceRegistrations)
		must.NoError(t, err)
		must.Eq(t, uint64(50), index)
	})

	t.Run("each job of the written-back allocations is sent once", func(t *testing.T) {
		// Review finding Important 4: the entry carried the full job of
		// every written-back allocation.
		s := setup(t, true)
		const n = 100
		var placed []*structs.Allocation
		for range n {
			placed = append(placed, alloc(s, structs.AllocClientStatusRunning))
		}
		upsert(t, s.pre, 30, placed...)

		req := build(t, s)
		must.Len(t, n, req.Stopped)
		must.Len(t, 1, req.StoppedJobs)
		for _, a := range req.Stopped {
			must.Nil(t, a.Job)
		}
		entry, err := structs.Encode(structs.RestoreReconcileRequestType, req)
		must.NoError(t, err)
		job, err := structs.Encode(structs.JobRegisterRequestType, s.job)
		must.NoError(t, err)
		t.Logf("entry for %d allocations of one job: %d bytes (one job: %d bytes)", n, len(entry), len(job))
		must.Less(t, n*len(job), len(entry))

		var decoded structs.RestoreReconcileRequest
		must.NoError(t, structs.Decode(entry[1:], &decoded))
		must.NoError(t, s.cur.RestoreReconcile(structs.RestoreReconcileRequestType, 50, &decoded))
		got, err := s.cur.AllocByID(nil, placed[0].ID)
		must.NoError(t, err)
		must.NotNil(t, got.Job, must.Sprint("the job is attached again"))
		must.Eq(t, s.job.ID, got.Job.ID)
		must.Eq(t, structs.AllocDesiredStatusStop, got.DesiredStatus)
	})

	t.Run("a written-back allocation is counted in its job summary", func(t *testing.T) {
		// Review finding Minor 2: not counted on insert, its later
		// completion took a running allocation off the summary.
		s := setup(t, true)
		newer := alloc(s, structs.AllocClientStatusRunning)
		upsert(t, s.pre, 30, newer)
		tg := newer.TaskGroup
		before, err := s.cur.JobSummaryByID(nil, s.job.Namespace, s.job.ID)
		must.NoError(t, err)

		must.NoError(t, s.cur.RestoreReconcile(structs.RestoreReconcileRequestType, 50, build(t, s)))
		summary, err := s.cur.JobSummaryByID(nil, s.job.Namespace, s.job.ID)
		must.NoError(t, err)
		must.Eq(t, before.Summary[tg].Running+1, summary.Summary[tg].Running)

		complete := newer.Copy()
		complete.ClientStatus = structs.AllocClientStatusComplete
		must.NoError(t, s.cur.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 60, []*structs.Allocation{complete}))
		summary, err = s.cur.JobSummaryByID(nil, s.job.Namespace, s.job.ID)
		must.NoError(t, err)
		must.Eq(t, before.Summary[tg].Running, summary.Summary[tg].Running)
		must.Eq(t, before.Summary[tg].Complete+1, summary.Summary[tg].Complete)
	})

	t.Run("a batch allocation of a finished job collected since does not run again", func(t *testing.T) {
		// Review finding Minor 3: marked lost, the batch reconciler ran the
		// finished work again.
		s := setup(t, true)
		collected := alloc(s, structs.AllocClientStatusRunning)
		upsert(t, s.cur, 30, collected)
		// Before the restore the job's work is done: only a completed
		// allocation is left, the collected one is gone.
		upsert(t, s.pre, 30, alloc(s, structs.AllocClientStatusComplete))
		job, err := s.pre.JobByID(nil, s.job.Namespace, s.job.ID)
		must.NoError(t, err)
		must.Eq(t, structs.JobStatusDead, job.Status)

		req, stats := buildStats(t, s)
		must.SliceEmpty(t, req.Lost)
		must.SliceEmpty(t, req.Evals)
		must.Len(t, 1, req.ClientUpdates)
		must.Eq(t, structs.AllocClientStatusComplete, req.ClientUpdates[0].ClientStatus)
		must.Eq(t, 1, stats.completed)
		must.Eq(t, 0, stats.replaced)
	})

	t.Run("a batch allocation of a stopped job collected since is replaced", func(t *testing.T) {
		// Re-review finding M3: a job dead because it was stopped did not
		// finish its work; the restored job is not stopped.
		s := setup(t, true)
		collected := alloc(s, structs.AllocClientStatusRunning)
		upsert(t, s.cur, 30, collected)
		upsert(t, s.pre, 30, alloc(s, structs.AllocClientStatusComplete))
		stopped := s.job.Copy()
		stopped.Stop = true
		must.NoError(t, s.pre.UpsertJob(structs.MsgTypeTestSetup, 40, nil, stopped))
		job, err := s.pre.JobByID(nil, s.job.Namespace, s.job.ID)
		must.NoError(t, err)
		must.Eq(t, structs.JobStatusDead, job.Status)
		must.True(t, job.Stop)

		req, stats := buildStats(t, s)
		must.Eq(t, []string{collected.ID}, req.Lost)
		must.Eq(t, 1, stats.replaced)
		must.Eq(t, 0, stats.completed)
	})

	t.Run("the counts of the summary", func(t *testing.T) {
		// Review finding Minor 8: a batch allocation that completed since
		// is not replaced.
		s := setup(t, true)
		done, lost := alloc(s, structs.AllocClientStatusRunning), alloc(s, structs.AllocClientStatusRunning)
		upsert(t, s.cur, 30, done, lost)
		upsert(t, s.pre, 30, done, lost)
		complete := done.Copy()
		complete.ClientStatus = structs.AllocClientStatusComplete
		stopped := lost.Copy()
		stopped.DesiredStatus = structs.AllocDesiredStatusStop
		upsert(t, s.pre, 40, stopped)
		must.NoError(t, s.pre.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 41, []*structs.Allocation{complete}))
		upsert(t, s.pre, 42, alloc(s, structs.AllocClientStatusRunning))

		_, stats := buildStats(t, s)
		must.Eq(t, restoreReconcileStats{stopped: 1, replaced: 1, completed: 1}, stats)
	})

	t.Run("applied twice", func(t *testing.T) {
		// Raft never applies an entry twice to one state; if it did, the
		// outcome would be the same.
		s := setup(t, true)
		a := alloc(s, structs.AllocClientStatusRunning)
		upsert(t, s.cur, 30, a)
		stopped := a.Copy()
		stopped.DesiredStatus = structs.AllocDesiredStatusStop
		upsert(t, s.pre, 30, a)
		upsert(t, s.pre, 40, stopped)
		upsert(t, s.pre, 41, alloc(s, structs.AllocClientStatusRunning))
		req := build(t, s)
		must.NoError(t, s.cur.RestoreReconcile(structs.RestoreReconcileRequestType, 50, req))
		first, err := s.cur.AllocByID(nil, a.ID)
		must.NoError(t, err)
		must.NoError(t, s.cur.RestoreReconcile(structs.RestoreReconcileRequestType, 50, req))
		second, err := s.cur.AllocByID(nil, a.ID)
		must.NoError(t, err)
		must.Eq(t, first.ClientStatus, second.ClientStatus)
		must.Eq(t, first.DesiredStatus, second.DesiredStatus)
		allocs, err := s.cur.AllocsByJob(nil, s.job.Namespace, s.job.ID, true)
		must.NoError(t, err)
		must.Len(t, 2, allocs)
	})

	t.Run("the reconcile is the same on every server", func(t *testing.T) {
		s := setup(t, true)
		a := alloc(s, structs.AllocClientStatusRunning)
		upsert(t, s.cur, 30, a)
		stopped := a.Copy()
		stopped.DesiredStatus = structs.AllocDesiredStatusStop
		upsert(t, s.pre, 30, a)
		upsert(t, s.pre, 40, stopped)
		req := build(t, s)
		req.RestoreID = uuid.Generate()

		// Two servers with the restored state apply the same entry.
		other := state.TestStateStore(t)
		must.NoError(t, other.UpsertJob(structs.MsgTypeTestSetup, 20, nil, s.job.Copy()))
		upsert(t, other, 30, a)
		for _, store := range []*state.StateStore{s.cur, other} {
			buf, err := structs.Encode(structs.RestoreReconcileRequestType, req)
			must.NoError(t, err)
			var decoded structs.RestoreReconcileRequest
			must.NoError(t, structs.Decode(buf[1:], &decoded))
			must.NoError(t, store.RestoreReconcile(structs.RestoreReconcileRequestType, 50, &decoded))
		}
		for _, store := range []*state.StateStore{s.cur, other} {
			got, err := store.AllocByID(nil, a.ID)
			must.NoError(t, err)
			must.Eq(t, structs.AllocClientStatusLost, got.ClientStatus)
			must.Eq(t, structs.AllocDesiredStatusStop, got.DesiredStatus)
			must.Eq(t, uint64(50), got.ModifyIndex)
			evals, err := store.EvalsByJob(nil, s.job.Namespace, s.job.ID)
			must.NoError(t, err)
			must.Len(t, 1, evals)
			must.Eq(t, req.Evals[0].ID, evals[0].ID)
		}
	})
}

// TestRestoreReconcile_Once: the failure path of a restore and the leader
// loop may both reconcile one mark (review finding Minor 4); only one entry
// is applied.
func TestRestoreReconcile_Once(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)

	node := registerSilentNode(t, srv)
	a := mock.Alloc()
	a.NodeID = node.ID
	must.NoError(t, srv.State().UpsertAllocs(structs.MsgTypeTestSetup, 5000, []*structs.Allocation{a}))
	_, _, err := srv.raftApply(structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: "once"})
	must.NoError(t, err)

	broker, err := srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics: map[structs.Topic][]string{structs.TopicAllocation: {"*"}}, Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.reconcileRestore()
		}()
	}
	wg.Wait()
	must.Nil(t, srv.fsm.pendingRestoreMark())

	indexes := map[uint64]bool{}
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		events, err := sub.Next(ctx)
		cancel()
		if err != nil {
			break
		}
		for _, e := range events.Events {
			if e.Type == structs.TypeBackupRestoreReconciled {
				indexes[events.Index] = true
			}
		}
	}
	must.MapLen(t, 1, indexes, must.Sprint("one reconcile entry"))
}

// TestRestoreResults_Bounded: outcomes no restore takes (a new leader
// reconciling the restore of another server) do not pile up (review finding
// Minor 9).
func TestRestoreResults_Bounded(t *testing.T) {
	ci.Parallel(t)

	var r restoreResults
	for i := range 100 {
		r.set(fmt.Sprintf("restore-%d", i), "summary")
	}
	r.lock.Lock()
	n := len(r.results)
	r.lock.Unlock()
	must.LessEq(t, maxRestoreResults, n)
	summary, ok := r.take("restore-99")
	must.True(t, ok)
	must.Eq(t, "summary", summary)
}

// TestOperator_RestoreBootstrapTouchOnly: restore-bootstrap restores a backup
// into a new cluster through Operator.SnapshotRestore. The state moves
// forward and the cluster is another one, so the reconcile only writes every
// allocation at its index: nothing is marked lost, written back or
// evaluated, and the nodes are not touched.
func TestOperator_RestoreBootstrapTouchOnly(t *testing.T) {
	ci.Parallel(t)

	src, cleanupSrc := TestServer(t, func(c *Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.NumSchedulers = 0
	})
	defer cleanupSrc()
	testutil.WaitForLeader(t, src.RPC)
	call := func(method string, args, reply any) error {
		codec := rpcClient(t, src)
		defer codec.Close()
		return msgpackrpc.CallWithCodec(codec, method, args, reply)
	}
	rt := newRestoreClientTest(t, src, call, func(job *structs.Job) {
		var resp structs.JobRegisterResponse
		must.NoError(t, call("Job.Register", &structs.JobRegisterRequest{Job: job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &resp))
	})
	rt.before()
	for range 20 {
		registerSilentNode(t, src) // the old cluster went on
	}
	snap := takeSnapshot(t, src)
	defer snap.Close()
	srcNode, err := src.State().NodeByID(nil, rt.node.ID)
	must.NoError(t, err)
	srcEvals, err := src.State().EvalsByJob(nil, rt.job.Namespace, rt.job.ID)
	must.NoError(t, err)

	dst, cleanupDst := TestServer(t, func(c *Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.NumSchedulers = 0
	})
	defer cleanupDst()
	testutil.WaitForLeader(t, dst.RPC)
	streamSnapshotRestore(t, dst, snap)

	store := dst.State()
	must.Nil(t, dst.fsm.pendingRestoreMark())
	index, err := store.Index(state.IndexRestoreReconcile)
	must.NoError(t, err)
	must.Positive(t, index)
	for _, id := range []string{rt.allocA.ID, rt.allocU.ID} {
		a, err := store.AllocByID(nil, id)
		must.NoError(t, err)
		must.Eq(t, index, a.AllocModifyIndex)
		must.Eq(t, structs.AllocDesiredStatusRun, a.DesiredStatus)
		must.Eq(t, structs.AllocClientStatusRunning, a.ClientStatus)
	}
	evals, err := store.EvalsByJob(nil, rt.job.Namespace, rt.job.ID)
	must.NoError(t, err)
	must.Eq(t, len(srcEvals), len(evals), must.Sprint("no evaluation"))
	node, err := store.NodeByID(nil, rt.node.ID)
	must.NoError(t, err)
	must.Eq(t, srcNode.ModifyIndex, node.ModifyIndex, must.Sprint("the nodes are not touched"))
	meta, err := store.ClusterMetadata(nil)
	must.NoError(t, err)
	must.StrHasPrefix(t, "snapshot-", meta.RestoreID)
}

// TestOperator_SnapshotRestoreFailureCancelsMark: a snapshot restore that
// fails before the Raft restore (a corrupt stream) removes its mark, and no
// reconcile follows.
func TestOperator_SnapshotRestoreFailureCancelsMark(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, func(c *Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.NumSchedulers = 0
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	node := registerSilentNode(t, srv)
	a := mock.Alloc()
	a.NodeID = node.ID
	must.NoError(t, srv.State().UpsertAllocs(structs.MsgTypeTestSetup, 5000, []*structs.Allocation{a}))

	resp := streamSnapshotRestoreResponse(t, srv, bytes.NewReader([]byte("not a snapshot archive")))
	must.NotEq(t, "", resp.ErrorMsg)

	must.Nil(t, srv.fsm.pendingRestoreMark())
	index, err := srv.State().Index(state.IndexRestoreReconcile)
	must.NoError(t, err)
	must.Eq(t, uint64(0), index)
	got, err := srv.State().AllocByID(nil, a.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(5000), got.AllocModifyIndex)
}

// TestRestoreReconcile_LeaderChangeTouchOnly: a new leader with a mark but
// without the state of before (here a mark whose restore never ran) applies
// the touch-only reconcile: every allocation at its index, nothing else.
func TestRestoreReconcile_LeaderChangeTouchOnly(t *testing.T) {
	ci.Parallel(t)

	ft, cleanup := newFullRestoreTest(t, 2)
	defer cleanup()
	old := ft.srv
	rt := newRestoreClientTest(t, old, ft.call, ft.registerJob)
	rt.before()
	evalsBefore, err := old.State().EvalsByJob(nil, rt.job.Namespace, rt.job.ID)
	must.NoError(t, err)

	_, _, err = old.raftApply(structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: "touch-only"})
	must.NoError(t, err)
	servers := append([]*Server{old}, ft.followers...)
	for _, s := range servers {
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
			p := s.fsm.pendingRestoreMark()
			return p != nil && p.restoreID == "touch-only" && p.pre == nil
		}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	}

	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		if !old.IsLeader() {
			return nil
		}
		return old.raft.LeadershipTransfer().Error()
	}), wait.Timeout(20*time.Second), wait.Gap(200*time.Millisecond)))

	// The reconcile removes the mark before it writes the state, so a
	// server without the mark may not have the reconcile in its state yet.
	for _, s := range servers {
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
			if s.fsm.pendingRestoreMark() != nil {
				return false
			}
			index, err := s.State().Index(state.IndexRestoreReconcile)
			return err == nil && index > 0
		}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	}
	store := old.State()
	index, err := store.Index(state.IndexRestoreReconcile)
	must.NoError(t, err)
	must.Positive(t, index)
	for _, id := range []string{rt.allocA.ID, rt.allocU.ID} {
		a, err := store.AllocByID(nil, id)
		must.NoError(t, err)
		must.Eq(t, index, a.AllocModifyIndex)
		must.Eq(t, structs.AllocDesiredStatusRun, a.DesiredStatus)
		must.Eq(t, structs.AllocClientStatusRunning, a.ClientStatus)
	}
	evals, err := store.EvalsByJob(nil, rt.job.Namespace, rt.job.ID)
	must.NoError(t, err)
	must.Eq(t, len(evalsBefore), len(evals))
}

// TestBackupEndpoint_FullRestoreClientViewCluster is the full restore on a
// three-server cluster: raft.Restore on the leader, the followers install
// the restored snapshot (lab run 20261205-172445, case gate).
func TestBackupEndpoint_FullRestoreClientViewCluster(t *testing.T) {
	ci.Parallel(t)

	ft, cleanup := newFullRestoreTest(t, 2)
	defer cleanup()
	rt := newRestoreClientTest(t, ft.srv, ft.call, ft.registerJob)

	first := rt.before()
	record := ft.save()
	seen := rt.after(first)

	requested, err := ft.request(record.ID, ft.root, "global", false)
	must.NoError(t, err)
	approved, err := ft.approve(requested.Restore.ID, ft.second, ft.identity.String())
	must.NoError(t, err)
	must.Eq(t, structs.BackupRestoreStatusComplete, approved.Restore.Status, must.Sprint(approved.Restore.StatusDescription))
	must.StrContains(t, approved.Restore.StatusDescription, "clients reconciled with the restored state")
	rt.check(seen)
}

// failedFuture is a Raft future that failed.
type failedFuture struct{ err error }

func (f failedFuture) Error() error { return f.err }

// TestBackupEndpoint_FullRestoreBarrierFailure: when the barrier after the
// restore mark fails because the leadership is lost (re-review 3 finding
// M2), the Raft restore is not attempted: the full restore fails with the
// cause in its record, the state is not replaced, and the mark is removed.
func TestBackupEndpoint_FullRestoreBarrierFailure(t *testing.T) {
	ci.Parallel(t)

	ft, cleanup := newFullRestoreTest(t, 0)
	defer cleanup()
	rt := newRestoreClientTest(t, ft.srv, ft.call, ft.registerJob)
	first := rt.before()
	record := ft.save()
	rt.after(first)

	ft.srv.restoreBarrier = func(time.Duration) raft.Future { return failedFuture{raft.ErrLeadershipLost} }

	requested, err := ft.request(record.ID, ft.root, "global", false)
	must.NoError(t, err)
	_, err = ft.approve(requested.Restore.ID, ft.second, ft.identity.String())
	must.ErrorContains(t, err, "failed to replicate the restore mark")

	restore := ft.restoreRecord(requested.Restore.ID)
	must.Eq(t, structs.BackupRestoreStatusFailed, restore.Status)
	must.StrContains(t, restore.StatusDescription, "failed to replicate the restore mark")
	must.StrContains(t, restore.StatusDescription, raft.ErrLeadershipLost.Error())

	// Not restored: B, placed after the backup, is still there and runs.
	b, err := ft.srv.State().AllocByID(nil, rt.allocB.ID)
	must.NoError(t, err)
	must.NotNil(t, b)
	must.Eq(t, structs.AllocDesiredStatusRun, b.DesiredStatus)
	must.Nil(t, ft.srv.fsm.pendingRestoreMark())
}

func TestRestoreLineage(t *testing.T) {
	ci.Parallel(t)

	newID := func() string { return "new-lineage" }
	tests := []struct {
		name                          string
		preClusterID, preLineage, now string
		want                          string
	}{
		{name: "same cluster ID with a lineage keeps it", preClusterID: "c1", preLineage: "l1", now: "c1", want: "l1"},
		{name: "a different cluster ID gets a new one", preClusterID: "c1", preLineage: "l1", now: "c2", want: "new-lineage"},
		{name: "an empty cluster ID before gets a new one", preClusterID: "", preLineage: "l1", now: "", want: "new-lineage"},
		{name: "same cluster ID without a lineage gets a new one", preClusterID: "c1", preLineage: "", now: "c1", want: "new-lineage"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.want, restoreLineage(tt.preClusterID, tt.preLineage, tt.now, newID))
		})
	}
}

// TestFSM_RestorePendingMarkRecordsHistory: the mark records the cluster ID
// and lineage of the state before the restore in every case, also when the
// restored state is newer and no state of before is kept.
func TestFSM_RestorePendingMarkRecordsHistory(t *testing.T) {
	ci.Parallel(t)

	meta := func(fsm *nomadFSM, index uint64) {
		fsmApply(t, fsm, structs.ClusterMetadataRequestType,
			structs.ClusterMetadata{ClusterID: "cluster-before", Lineage: "lineage-before", CreateTime: 1}, index)
	}
	fsm := testFSM(t)
	meta(fsm, 500)
	fsmApply(t, fsm, structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: "r1"}, 600)

	ahead := testFSM(t)
	fsmApply(t, ahead, structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: mock.Node()}, 2000)
	snap := fsmPersist(t, ahead)
	fsmRestore(t, fsm, snap)

	p := fsm.pendingRestoreMark()
	must.NotNil(t, p)
	must.Nil(t, p.pre, must.Sprint("moved forward: no state of before"))
	must.Eq(t, "cluster-before", p.preClusterID)
	must.Eq(t, "lineage-before", p.preLineage)

	// A second mark keeps what the first recorded.
	fsmApply(t, fsm, structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: "r2"}, 2100)
	p = fsm.pendingRestoreMark()
	must.Eq(t, "cluster-before", p.preClusterID)
	must.Eq(t, "lineage-before", p.preLineage)
}

// TestRestoreReconcile_LineageKeptOnFullRestore: a restore inside the same
// history keeps its lineage.
func TestRestoreReconcile_LineageKeptOnFullRestore(t *testing.T) {
	ci.Parallel(t)

	ft, cleanup := newFullRestoreTest(t, 0)
	defer cleanup()
	srv := ft.srv

	before, err := srv.State().ClusterMetadata(nil)
	must.NoError(t, err)
	must.NotEq(t, "", before.Lineage)

	record := ft.save()
	ft.registerJob(mock.Job())
	requested, err := ft.request(record.ID, ft.root, "global", false)
	must.NoError(t, err)
	approved, err := ft.approve(requested.Restore.ID, ft.second, ft.identity.String())
	must.NoError(t, err)
	must.Eq(t, structs.BackupRestoreStatusComplete, approved.Restore.Status,
		must.Sprint(approved.Restore.StatusDescription))

	after, err := srv.State().ClusterMetadata(nil)
	must.NoError(t, err)
	must.Eq(t, before.ClusterID, after.ClusterID)
	must.Eq(t, before.Lineage, after.Lineage)
	must.NotEq(t, "", after.RestoreID, must.Sprint("the reconcile ran"))
}

// TestRestoreReconcile_MarkWithoutRestoreKeepsLineage: a mark whose restore
// never replaced the state on this server (the next leader reconciles it) does
// not change the history: the lineage stays.
func TestRestoreReconcile_MarkWithoutRestoreKeepsLineage(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, func(c *Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.NumSchedulers = 0
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	before, err := srv.State().ClusterMetadata(nil)
	must.NoError(t, err)
	must.NotEq(t, "", before.Lineage)

	_, _, err = srv.raftApply(structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: "mark-only"})
	must.NoError(t, err)
	p := srv.fsm.pendingRestoreMark()
	must.NotNil(t, p)
	must.False(t, p.preNoted)

	srv.reconcileRestore()

	must.Nil(t, srv.fsm.pendingRestoreMark())
	after, err := srv.State().ClusterMetadata(nil)
	must.NoError(t, err)
	must.Eq(t, "mark-only", after.RestoreID, must.Sprint("the reconcile ran"))
	must.Eq(t, before.ClusterID, after.ClusterID)
	must.Eq(t, before.Lineage, after.Lineage)
}

// TestNodeResync_RestoreBootstrapNewLineage: a restore-bootstrap (a snapshot
// of another cluster restored into a new one) gives the new cluster a new
// lineage, the same on every server.
func TestNodeResync_RestoreBootstrapNewLineage(t *testing.T) {
	ci.Parallel(t)

	src, cleanupSrc := TestServer(t, func(c *Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.NumSchedulers = 0
	})
	defer cleanupSrc()
	testutil.WaitForLeader(t, src.RPC)
	srcMeta, err := src.State().ClusterMetadata(nil)
	must.NoError(t, err)
	must.NotEq(t, "", srcMeta.Lineage)
	snap := takeSnapshot(t, src)
	defer snap.Close()

	dst, cleanupDst := TestServer(t, func(c *Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.NumSchedulers = 0
	})
	defer cleanupDst()
	testutil.WaitForLeader(t, dst.RPC)
	dstBefore, err := dst.State().ClusterMetadata(nil)
	must.NoError(t, err)
	must.NotEq(t, "", dstBefore.Lineage)

	streamSnapshotRestore(t, dst, snap)

	after, err := dst.State().ClusterMetadata(nil)
	must.NoError(t, err)
	must.Eq(t, srcMeta.ClusterID, after.ClusterID, must.Sprint("the restored state is the backup's cluster"))
	must.NotEq(t, "", after.Lineage)
	must.NotEq(t, srcMeta.Lineage, after.Lineage)
	must.NotEq(t, dstBefore.Lineage, after.Lineage)

	// The value is in the entry: another server that applies the same
	// restore reconcile ends with the same lineage.
	req := &structs.RestoreReconcileRequest{RestoreID: after.RestoreID, Lineage: after.Lineage}
	a, b := testFSM(t), testFSM(t)
	for _, fsm := range []*nomadFSM{a, b} {
		fsmApply(t, fsm, structs.ClusterMetadataRequestType,
			structs.ClusterMetadata{ClusterID: after.ClusterID, Lineage: "old", CreateTime: 1}, 10)
		fsmApply(t, fsm, structs.RestoreReconcileRequestType|structs.IgnoreUnknownTypeFlag, req, 20)
	}
	for _, fsm := range []*nomadFSM{a, b} {
		m, err := fsm.State().ClusterMetadata(nil)
		must.NoError(t, err)
		must.Eq(t, after.Lineage, m.Lineage)
	}

	// An entry without a lineage keeps the stored one.
	fsmApply(t, a, structs.RestoreReconcileRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestoreReconcileRequest{RestoreID: "next"}, 30)
	m, err := a.State().ClusterMetadata(nil)
	must.NoError(t, err)
	must.Eq(t, after.Lineage, m.Lineage)
}

// TestNodeResync_LeaderKilledBetweenMarkAndRegister: the leader that
// committed a resync mark is lost before the client registers again (design
// restore-bootstrap-surviving-clients §5.1). The new leader answers the
// client's next report from the open mark, with the same mark index and
// without a second commit, and the client's registration then completes it.
func TestNodeResync_LeaderKilledBetweenMarkAndRegister(t *testing.T) {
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
	for _, s := range servers {
		if s.IsLeader() {
			leader = s
		}
	}
	must.NotNil(t, leader)
	lineage := resyncWaitSettled(t, leader)

	// A node of another history registers: the leader commits the mark.
	node := mock.Node()
	origin := &structs.StateOrigin{Lineage: "other", Index: 5000, AutoResync: true}
	first := resyncRegister(t, rpcClient(t, leader), node, origin)
	must.NotNil(t, first.Resync)
	must.Positive(t, first.Resync.MarkIndex)
	must.Eq(t, lineage, first.Resync.Lineage)

	// The leader is lost before the client registers again.
	must.NoError(t, leader.Shutdown())
	var next *Server
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		for _, s := range servers {
			if s != leader && s.IsLeader() {
				next = s
				return true
			}
		}
		return false
	}), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)), must.Sprint("a new leader"))
	must.Eq(t, lineage, resyncWaitSettled(t, next))

	marked, err := next.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.NotNil(t, marked.Resync)
	must.Eq(t, first.Resync.MarkIndex, marked.Resync.RequestedIndex)

	// The client's heartbeat (its reply was lost, say) is answered from the
	// open mark: same mark, nothing written.
	codec := rpcClient(t, next)
	again := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, origin)
	must.NotNil(t, again.Resync)
	must.Eq(t, *first.Resync, *again.Resync)
	after, err := next.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, marked.ModifyIndex, after.ModifyIndex)
	must.Eq(t, structs.NodeStatusInit, after.Status)

	// The client's registration with the adopted lineage completes it.
	done := resyncRegister(t, codec, node, &structs.StateOrigin{Lineage: lineage, Index: 0, AutoResync: true})
	must.Nil(t, done.Resync)
	must.Eq(t, lineage, done.Lineage)
	completed, err := next.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, completed.Resync)
}

// TestNodeResync_LostRestoreMarkIndexReason: a client of this history that
// reports an index above the leader's applied index (a restore whose mark
// was lost, design restore-bootstrap-surviving-clients §5.7) is marked with
// the reason "index": its allocations are lost and the event says why.
func TestNodeResync_LostRestoreMarkIndexReason(t *testing.T) {
	ci.Parallel(t)
	s, codec, lineage := resyncTestServer(t, nil)

	node := mock.Node()
	reg := resyncRegister(t, codec, node, &structs.StateOrigin{AutoResync: true})
	must.Eq(t, lineage, reg.Lineage)
	allocs := resyncRunningAllocs(t, s, node, 2)

	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicNode: {node.ID}},
		Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	// The lineage is the cluster's: only the index is above.
	applied := s.raft.AppliedIndex()
	origin := &structs.StateOrigin{Lineage: lineage, Index: applied + 1000, AutoResync: true}
	resp := resyncHeartbeat(t, codec, node.ID, structs.NodeStatusReady, origin)
	must.NotNil(t, resp.Resync)
	must.Eq(t, lineage, resp.Resync.Lineage)
	must.Eq(t, *origin, resp.Resync.Reported)

	got, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.NotNil(t, got.Resync)
	must.Eq(t, structs.NodeResyncReasonIndex, got.Resync.Reason)
	must.Eq(t, structs.NodeStatusInit, got.Status)
	last := got.Events[len(got.Events)-1]
	must.Eq(t, structs.NodeResyncReasonIndex, last.Details["reason"])
	must.Eq(t, lineage, last.Details["reported_lineage"])
	must.Eq(t, lineage, last.Details["cluster_lineage"])
	must.Eq(t, "2", last.Details["lost"])
	for _, a := range allocs {
		out, err := s.State().AllocByID(nil, a.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocClientStatusLost, out.ClientStatus)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		events, err := sub.Next(ctx)
		must.NoError(t, err, must.Sprint("no NodeResyncRequired event"))
		if slices.ContainsFunc(events.Events, func(e structs.Event) bool { return e.Type == structs.TypeNodeResyncRequired }) {
			break
		}
	}

	// Once it registers again from index 0, it is in step.
	done := resyncRegister(t, codec, node, &structs.StateOrigin{Lineage: lineage, Index: 0, AutoResync: true})
	must.Nil(t, done.Resync)
	completed, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, completed.Resync)
}
