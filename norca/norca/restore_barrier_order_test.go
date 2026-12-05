// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/snapshot"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// The order of restoreRaftArchive is what lets the followers apply the
// restore mark: the mark is committed, then a barrier replicates its commit,
// then the Raft restore compacts the log. Without the barrier, or with the
// barrier after the Raft restore, the followers get the snapshot before they
// learn the mark is committed (lab run 20261205-172445). These tests pin the
// order through the barrier hook (review restore-rereview3 M3).

// barrierOrderHold is how long the probe holds the barrier while the test
// checks that the Raft restore does not start.
const barrierOrderHold = 500 * time.Millisecond

// barrierObservation is the state the leader has when the barrier is called.
type barrierObservation struct {
	mark   *pendingRestore
	allocB *structs.Allocation
	err    error
}

// barrierOrderProbe replaces the barrier after the restore mark. It records
// the state of the leader when it is called, holds the call until the test
// releases it, then runs the real Raft barrier.
type barrierOrderProbe struct {
	srv      *Server
	allocBID string

	calls       atomic.Int32
	called      chan barrierObservation
	release     chan struct{}
	releaseOnce sync.Once
}

func newBarrierOrderProbe(srv *Server, allocBID string) *barrierOrderProbe {
	p := &barrierOrderProbe{
		srv:      srv,
		allocBID: allocBID,
		called:   make(chan barrierObservation, 1),
		release:  make(chan struct{}),
	}
	srv.restoreBarrier = p.barrier
	return p
}

func (p *barrierOrderProbe) observe() barrierObservation {
	b, err := p.srv.State().AllocByID(nil, p.allocBID)
	return barrierObservation{mark: p.srv.fsm.pendingRestoreMark(), allocB: b, err: err}
}

func (p *barrierOrderProbe) barrier(timeout time.Duration) raft.Future {
	if p.calls.Add(1) == 1 {
		p.called <- p.observe()
	}
	<-p.release
	return p.srv.raft.Barrier(timeout)
}

func (p *barrierOrderProbe) releaseBarrier() {
	p.releaseOnce.Do(func() { close(p.release) })
}

// checkPreRestore asserts the restore mark is committed on the leader and the
// state is still the one of before the restore: B, placed after the
// snapshot, runs, and no restore replaced the state under the mark.
func checkPreRestore(t *testing.T, obs barrierObservation, when string) {
	t.Helper()
	must.NotNil(t, obs.mark, must.Sprintf("%s: the restore mark is committed before the barrier", when))
	must.NotEq(t, "", obs.mark.restoreID)
	must.Nil(t, obs.mark.pre, must.Sprintf("%s: the Raft restore has not replaced the state", when))
	must.NoError(t, obs.err)
	must.NotNil(t, obs.allocB, must.Sprintf("%s: the state is the one of before the restore", when))
	must.Eq(t, structs.AllocDesiredStatusRun, obs.allocB.DesiredStatus)
}

// run runs a restore and checks the order: the barrier is called with the
// mark committed and the state not restored, and the restore does not go on
// while the barrier is held. It returns when the restore returned.
func (p *barrierOrderProbe) run(t *testing.T, restore func()) {
	t.Helper()
	// A failed check must not leave the restore blocked in the barrier:
	// the server shutdown would wait for it.
	defer p.releaseBarrier()
	done := make(chan struct{})
	go func() {
		defer close(done)
		restore()
	}()

	select {
	case obs := <-p.called:
		checkPreRestore(t, obs, "barrier called")
	case <-done:
		t.Fatal("the restore returned without calling the barrier after the restore mark")
	case <-time.After(60 * time.Second):
		t.Fatal("the barrier after the restore mark was not called")
	}

	select {
	case <-done:
		t.Fatal("the restore returned while the barrier was held")
	case <-time.After(barrierOrderHold):
	}
	checkPreRestore(t, p.observe(), "barrier held")

	p.releaseBarrier()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the restore did not return after the barrier")
	}
	must.Eq(t, int32(1), p.calls.Load(), must.Sprint("one barrier per restore"))
}

// TestBackupEndpoint_FullRestoreBarrierOrder: a full restore on a cluster
// commits the mark, then calls the barrier, then restores.
func TestBackupEndpoint_FullRestoreBarrierOrder(t *testing.T) {
	ci.Parallel(t)

	ft, cleanup := newFullRestoreTest(t, 2)
	defer cleanup()
	rt := newRestoreClientTest(t, ft.srv, ft.call, ft.registerJob)
	first := rt.before()
	record := ft.save()
	seen := rt.after(first)

	requested, err := ft.request(record.ID, ft.root, "global", false)
	must.NoError(t, err)

	probe := newBarrierOrderProbe(ft.srv, rt.allocB.ID)
	var (
		approved   *structs.BackupRestoreResponse
		approveErr error
	)
	probe.run(t, func() {
		approved, approveErr = ft.approve(requested.Restore.ID, ft.second, ft.identity.String())
	})
	must.NoError(t, approveErr)
	must.Eq(t, structs.BackupRestoreStatusComplete, approved.Restore.Status, must.Sprint(approved.Restore.StatusDescription))
	rt.check(seen)
	must.Nil(t, ft.srv.fsm.pendingRestoreMark())
}

// TestOperator_SnapshotRestoreBarrierOrder: an operator snapshot restore
// commits the mark, then calls the barrier, then restores.
func TestOperator_SnapshotRestoreBarrierOrder(t *testing.T) {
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
	snap, err := snapshot.New(srv.logger, srv.raft)
	must.NoError(t, err)
	defer snap.Close()
	seen := rt.after(first)

	probe := newBarrierOrderProbe(srv, rt.allocB.ID)
	var resp *structs.SnapshotRestoreResponse
	probe.run(t, func() { resp = streamSnapshotRestoreResponse(t, srv, snap) })
	must.NotNil(t, resp)
	must.Eq(t, "", resp.ErrorMsg)
	rt.check(seen)
	must.Nil(t, srv.fsm.pendingRestoreMark())
}
