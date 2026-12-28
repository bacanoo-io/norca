// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
)

// TestRPC_ConsistentRead_LeaderAgain has a leader that loses the leadership and
// gets it back before its leader loop has noticed. Another server led in
// between, and the state of the first one lacks a write of that time. It must
// not serve a consistent read, nor a default one, before the barrier of its new
// term.
func TestRPC_ConsistentRead_LeaderAgain(t *testing.T) {
	ci.Parallel(t)

	servers := make([]*Server, 3)
	for i := range servers {
		s, cleanup := TestServer(t, func(c *Config) {
			c.BootstrapExpect = 3
			c.NumSchedulers = 0
			c.RPCHoldTimeout = 100 * time.Millisecond
			// Leaders change only when the test wants it, also on a busy machine.
			c.RaftConfig.HeartbeatTimeout = 3 * time.Second
			c.RaftConfig.ElectionTimeout = 3 * time.Second
			c.RaftConfig.LeaderLeaseTimeout = 3 * time.Second
		})
		t.Cleanup(cleanup)
		servers[i] = s
	}
	TestJoin(t, servers...)
	waitForRegion(t, "three voters and a ready leader", func() error {
		if err := onlyVoters(servers); err != nil {
			return err
		}
		if !leaderOf(servers).isReadyForConsistentReads() {
			return errors.New("the leader is not ready")
		}
		return nil
	})
	first := leaderOf(servers)
	second := servers[0]
	if second == first {
		second = servers[1]
	}
	transfer := func(from, to *Server) {
		t.Helper()
		must.NoError(t, from.raft.LeadershipTransferToServer(
			raft.ServerID(to.config.NodeID), to.raftTransport.LocalAddr()).Error())
		waitForRegion(t, "the next leader", func() error {
			if !to.IsLeader() {
				return errors.New("not the leader yet")
			}
			return nil
		})
	}

	// The leader loop establishes the leadership again and then waits to hand
	// over the result, so it does not see that the leadership is lost.
	token := first.getLeaderAcl()
	loopHeld := make(chan error)
	first.reassertLeaderCh <- loopHeld
	waitForRegion(t, "the leadership established again", func() error {
		if now := first.getLeaderAcl(); now == "" || now == token || !first.isReadyForConsistentReads() {
			return errors.New("not yet")
		}
		return nil
	})

	// Its state machine takes no entries: each one needs this lock first.
	first.fsm.timetable.l.Lock()
	released := false
	release := func() {
		if !released {
			released = true
			first.fsm.timetable.l.Unlock()
			must.NoError(t, <-loopHeld)
		}
	}
	defer release()

	transfer(first, second)
	job := mock.Job()
	waitForRegion(t, "a write through the second leader", func() error {
		return second.RPC("Job.Register", &structs.JobRegisterRequest{
			Job:          job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
		}, new(structs.JobRegisterResponse))
	})
	transfer(second, first)

	read := func(consistent bool) (int, error) {
		var resp structs.JobListResponse
		err := first.RPC("Job.List", &structs.JobListRequest{QueryOptions: structs.QueryOptions{
			Region: "global", Namespace: job.Namespace, Consistent: consistent,
		}}, &resp)
		return len(resp.Jobs), err
	}
	for _, consistent := range []bool{true, false} {
		n, err := read(consistent)
		must.ErrorContains(t, err, structs.ErrNotReadyForConsistentReads.Error(),
			must.Sprintf("consistent: %v, jobs read: %d", consistent, n))
	}
	// The leadership is confirmed, but not the state.
	must.NoError(t, first.raft.VerifyLeader().Error())
	must.ErrorIs(t, first.verifyLeaderForRead(), structs.ErrNotReadyForConsistentReads)

	// Once its state has caught up, the server is ready in the new term.
	release()
	waitForRegion(t, "a consistent read of the write", func() error {
		n, err := read(true)
		if err == nil && n != 1 {
			t.Fatalf("a consistent read has %d jobs", n)
		}
		return err
	})
}
