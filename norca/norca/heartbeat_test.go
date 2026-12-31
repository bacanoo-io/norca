// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	memdb "github.com/hashicorp/go-memdb"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"github.com/stretchr/testify/require"
)

func TestHeartbeat_InitializeHeartbeatTimers(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	node := mock.Node()
	state := s1.fsm.State()
	err := state.UpsertNode(structs.MsgTypeTestSetup, 1, node)
	if err != nil {
		t.Fatalf("err: %v", err)
	}

	// Reset the heartbeat timers
	err = s1.initializeHeartbeatTimers()
	if err != nil {
		t.Fatalf("err: %v", err)
	}

	// Check that we have a timer
	_, ok := heartbeatTimerOf(s1, node.ID)
	if !ok {
		t.Fatalf("missing heartbeat timer")
	}
}

func TestHeartbeat_ResetHeartbeatTimer(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	// Create a new timer
	ttl, err := s1.resetHeartbeatTimer("test")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if ttl < s1.config.MinHeartbeatTTL || ttl > 2*s1.config.MinHeartbeatTTL {
		t.Fatalf("bad: %#v", ttl)
	}

	// Check that we have a timer
	_, ok := heartbeatTimerOf(s1, "test")
	if !ok {
		t.Fatalf("missing heartbeat timer")
	}
}

func TestHeartbeat_ResetHeartbeatTimer_Nonleader(t *testing.T) {
	ci.Parallel(t)
	require := require.New(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) {
		c.BootstrapExpect = 3 // Won't become leader
	})
	defer cleanupS1()

	require.False(s1.IsLeader())

	// Create a new timer
	_, err := s1.resetHeartbeatTimer("test")
	require.NotNil(err)
	require.EqualError(err, heartbeatNotLeader)
}

func TestHeartbeat_ResetHeartbeatTimerLocked(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	s1.heartbeatTimersLock.Lock()
	s1.resetHeartbeatTimerLocked("foo", 5*time.Millisecond)
	s1.heartbeatTimersLock.Unlock()

	if _, ok := heartbeatTimerOf(s1, "foo"); !ok {
		t.Fatalf("missing timer")
	}

	time.Sleep(time.Duration(testutil.TestMultiplier()*10) * time.Millisecond)

	if _, ok := heartbeatTimerOf(s1, "foo"); ok {
		t.Fatalf("timer should be gone")
	}
}

func TestHeartbeat_ResetHeartbeatTimerLocked_Renew(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	s1.heartbeatTimersLock.Lock()
	s1.resetHeartbeatTimerLocked("foo", 30*time.Millisecond)
	s1.heartbeatTimersLock.Unlock()

	if _, ok := heartbeatTimerOf(s1, "foo"); !ok {
		t.Fatalf("missing timer")
	}

	time.Sleep(2 * time.Millisecond)

	// Renew the heartbeat
	s1.heartbeatTimersLock.Lock()
	s1.resetHeartbeatTimerLocked("foo", 30*time.Millisecond)
	s1.heartbeatTimersLock.Unlock()
	renew := time.Now()

	// Watch for invalidation
	for time.Now().Sub(renew) < time.Duration(testutil.TestMultiplier()*100)*time.Millisecond {
		_, ok := heartbeatTimerOf(s1, "foo")
		if !ok {
			end := time.Now()
			if diff := end.Sub(renew); diff < 30*time.Millisecond {
				t.Fatalf("early invalidate %v", diff)
			}
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("should have expired")
}

func TestHeartbeat_InvalidateHeartbeat(t *testing.T) {
	ci.Parallel(t)
	require := require.New(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	// Create a node
	node := mock.Node()
	state := s1.fsm.State()
	require.NoError(state.UpsertNode(structs.MsgTypeTestSetup, 1, node))

	// This should cause a status update
	s1.invalidateHeartbeat(node.ID)

	// Check it is updated
	ws := memdb.NewWatchSet()
	out, err := state.NodeByID(ws, node.ID)
	require.NoError(err)
	require.True(out.TerminalStatus())
	require.Len(out.Events, 2)
	require.Equal(NodeHeartbeatEventMissed, out.Events[1].Message)
}

// TestHeartbeat_InvalidateHeartbeat_ACL asserts that the leader marks a node
// down with ACLs enabled, where Node.UpdateStatus checks the caller.
func TestHeartbeat_InvalidateHeartbeat_ACL(t *testing.T) {
	ci.Parallel(t)

	s1, _, cleanupS1 := TestACLServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	node := mock.Node()
	store := s1.fsm.State()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1, node))

	s1.invalidateHeartbeat(node.ID)

	out, err := store.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.True(t, out.TerminalStatus())
}

// The write that marks a node can fail, for example while the servers have no majority. The node has
// no timer then and sends nothing, so the leader has to try again: it looked ready for good.
func TestHeartbeat_InvalidateHeartbeat_WriteFails(t *testing.T) {
	ci.Parallel(t)

	s1, _, cleanupS1 := TestACLServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)
	store := s1.fsm.State()
	s1.nodeHeartbeater.retryInterval = 100 * time.Millisecond

	gone, back := mock.Node(), mock.Node()
	alloc := mock.Alloc()
	alloc.NodeID = gone.ID
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, gone))
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1001, back))
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1002, nil, alloc.Job))
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1003, []*structs.Allocation{alloc}))
	must.NoError(t, s1.clearAllHeartbeatTimers())
	must.NoError(t, s1.initializeHeartbeatTimers())
	status := func(node *structs.Node) string {
		t.Helper()
		out, err := store.NodeByID(nil, node.ID)
		must.NoError(t, err)
		return out.Status
	}

	// Without its token the leader may not write.
	token := s1.getLeaderAcl()
	s1.setLeaderAcl("")
	s1.invalidateHeartbeat(gone.ID)
	s1.invalidateHeartbeat(back.ID)
	must.Eq(t, structs.NodeStatusReady, status(gone))
	must.Eq(t, 2, s1.activeHeartbeats())
	must.True(t, s1.unheardNodes()(gone.ID)) // it looks ready and can be gone

	// The heartbeat of a node takes the place of the next try.
	_, err := s1.resetHeartbeatTimer(back.ID)
	must.NoError(t, err)

	time.Sleep(300 * time.Millisecond) // some tries that fail too
	must.Eq(t, structs.NodeStatusReady, status(gone))
	s1.setLeaderAcl(token)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return status(gone) == structs.NodeStatusDown }),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		evals, err := store.EvalsByJob(nil, alloc.Namespace, alloc.JobID)
		return err == nil && len(evals) > 0
	}), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
	must.Eq(t, structs.NodeStatusReady, status(back))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return s1.activeHeartbeats() == 1 }),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
	// The node leaves the list after its evaluations are made.
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return s1.unheardNodes() == nil }),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
}

// The status can be written and what comes after it fail. The next try makes the evaluations, and
// does not tell of the missed heartbeat again.
func TestHeartbeat_InvalidateHeartbeat_TryAgainWhenDown(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)
	store := s1.fsm.State()

	node, alloc := mock.Node(), mock.Alloc()
	node.Status = structs.NodeStatusDown
	alloc.NodeID = node.ID
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1001, nil, alloc.Job))
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1002, []*structs.Allocation{alloc}))
	before, err := store.NodeByID(nil, node.ID)
	must.NoError(t, err)

	s1.invalidateHeartbeat(node.ID)
	after, err := store.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeStatusDown, after.Status)
	must.Len(t, len(before.Events), after.Events)
	evals, err := store.EvalsByJob(nil, alloc.Namespace, alloc.JobID)
	must.NoError(t, err)
	must.Len(t, 1, evals)
}

func TestHeartbeat_ClearHeartbeatTimer(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	s1.heartbeatTimersLock.Lock()
	s1.resetHeartbeatTimerLocked("foo", 5*time.Millisecond)
	s1.heartbeatTimersLock.Unlock()

	err := s1.clearHeartbeatTimer("foo")
	if err != nil {
		t.Fatalf("err: %v", err)
	}

	if _, ok := heartbeatTimerOf(s1, "foo"); ok {
		t.Fatalf("timer should be gone")
	}
}

func TestHeartbeat_ClearAllHeartbeatTimers(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	s1.heartbeatTimersLock.Lock()
	s1.resetHeartbeatTimerLocked("foo", 10*time.Millisecond)
	s1.resetHeartbeatTimerLocked("bar", 10*time.Millisecond)
	s1.resetHeartbeatTimerLocked("baz", 10*time.Millisecond)
	s1.heartbeatTimersLock.Unlock()

	err := s1.clearAllHeartbeatTimers()
	if err != nil {
		t.Fatalf("err: %v", err)
	}

	if len(s1.heartbeatTimers) != 0 {
		t.Fatalf("timers should be gone")
	}
}

func TestHeartbeat_Server_HeartbeatTTL_Failover(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) {
		c.BootstrapExpect = 3
	})
	defer cleanupS1()

	s2, cleanupS2 := TestServer(t, func(c *Config) {
		c.BootstrapExpect = 3
	})
	defer cleanupS2()

	s3, cleanupS3 := TestServer(t, func(c *Config) {
		c.BootstrapExpect = 3
	})
	defer cleanupS3()
	servers := []*Server{s1, s2, s3}
	TestJoin(t, s1, s2, s3)

	leader := waitForStableLeadership(t, servers)
	codec := rpcClient(t, leader)

	// Create the register request
	node := mock.Node()
	req := &structs.NodeRegisterRequest{
		Node:         node,
		WriteRequest: structs.WriteRequest{Region: "global"},
	}

	// Fetch the response
	var resp structs.GenericResponse
	if err := msgpackrpc.CallWithCodec(codec, "Node.Register", req, &resp); err != nil {
		t.Fatalf("err: %v", err)
	}

	// Check that heartbeatTimers has the heartbeat ID
	if _, ok := heartbeatTimerOf(leader, node.ID); !ok {
		t.Fatalf("missing heartbeat timer")
	}

	// Shutdown the leader!
	leader.Shutdown()

	// heartbeatTimers should be cleared on leader shutdown
	testutil.WaitForResult(func() (bool, error) {
		return heartbeatTimerCount(leader) == 0, nil
	}, func(err error) {
		t.Fatalf("heartbeat timers should be empty on the shutdown leader")
	})

	// Find the new leader
	testutil.WaitForResult(func() (bool, error) {
		leader = nil
		for _, s := range servers {
			if s.IsLeader() {
				leader = s
			}
		}
		if leader == nil {
			return false, fmt.Errorf("Should have a new leader")
		}

		// Ensure heartbeat timer is restored
		if _, ok := heartbeatTimerOf(leader, node.ID); !ok {
			return false, fmt.Errorf("missing heartbeat timer")
		}

		return true, nil
	}, func(err error) {
		t.Fatalf("err: %s", err)
	})
}

func TestHeartbeat_InvalidateHeartbeat_DisconnectedClient(t *testing.T) {
	ci.Parallel(t)

	type testCase struct {
		name                string
		now                 time.Time
		maxClientDisconnect *time.Duration
		expectedNodeStatus  string
	}

	testCases := []testCase{
		{
			name:                "has-pending-reconnects",
			now:                 time.Now().UTC(),
			maxClientDisconnect: pointer.Of(5 * time.Second),
			expectedNodeStatus:  structs.NodeStatusDisconnected,
		},
		{
			name:                "has-expired-reconnects",
			maxClientDisconnect: pointer.Of(5 * time.Second),
			now:                 time.Now().UTC().Add(-10 * time.Second),
			expectedNodeStatus:  structs.NodeStatusDown,
		},
		{
			name:                "has-expired-reconnects-equal-timestamp",
			maxClientDisconnect: pointer.Of(5 * time.Second),
			now:                 time.Now().UTC().Add(-5 * time.Second),
			expectedNodeStatus:  structs.NodeStatusDown,
		},
		{
			name:                "has-no-reconnects",
			now:                 time.Now().UTC(),
			maxClientDisconnect: nil,
			expectedNodeStatus:  structs.NodeStatusDown,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s1, cleanupS1 := TestServer(t, nil)
			defer cleanupS1()
			testutil.WaitForLeader(t, s1.RPC)

			// Create a node
			node := mock.Node()
			state := s1.fsm.State()
			require.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1, node))

			alloc := mock.Alloc()
			alloc.NodeID = node.ID
			alloc.Job.TaskGroups[0].MaxClientDisconnect = tc.maxClientDisconnect
			alloc.ClientStatus = structs.AllocClientStatusUnknown
			alloc.AllocStates = []*structs.AllocState{{
				Field: structs.AllocStateFieldClientStatus,
				Value: structs.AllocClientStatusUnknown,
				Time:  tc.now,
			}}
			require.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 2, []*structs.Allocation{alloc}))

			// Trigger status update
			s1.invalidateHeartbeat(node.ID)
			out, err := state.NodeByID(nil, node.ID)
			require.NoError(t, err)
			require.Equal(t, tc.expectedNodeStatus, out.Status)
		})
	}
}

// TestHeartbeat_InvalidateHeartbeat_GCedNode asserts that the timer of a
// node that was garbage collected meanwhile expires without a panic.
func TestHeartbeat_InvalidateHeartbeat_GCedNode(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	node := mock.Node()
	store := s1.fsm.State()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1, node))
	must.NoError(t, store.DeleteNode(structs.MsgTypeTestSetup, 2, []string{node.ID}))

	s1.invalidateHeartbeat(node.ID)

	out, err := store.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, out)
}

// heartbeatTimerOf reads the heartbeat timer of a node under the lock of the
// timers: the timer's own goroutine deletes it when it fires.
func heartbeatTimerOf(s *Server, id string) (*nodeTimer, bool) {
	s.heartbeatTimersLock.Lock()
	defer s.heartbeatTimersLock.Unlock()
	t, ok := s.heartbeatTimers[id]
	return t, ok
}

// heartbeatTimerCount counts the heartbeat timers under their lock.
func heartbeatTimerCount(s *Server) int {
	s.heartbeatTimersLock.Lock()
	defer s.heartbeatTimersLock.Unlock()
	return len(s.heartbeatTimers)
}

// TestHeartbeat_UnheardNodes: a new leader has heard of no node. Each one is heard of with its
// first heartbeat or registration, or once its time is over and it was marked as down.
func TestHeartbeat_UnheardNodes(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) { c.FailoverHeartbeatTTL = time.Hour })
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return s1.unheardNodes() == nil }),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))

	beats, registers, expires, purged, early := mock.Node(), mock.Node(), mock.Node(), mock.Node(), mock.Node()
	down := mock.Node()
	down.Status = structs.NodeStatusDown
	for i, node := range []*structs.Node{beats, registers, expires, purged, early, down} {
		must.NoError(t, s1.State().UpsertNode(structs.MsgTypeTestSetup, 1000+uint64(i), node))
	}
	must.NoError(t, s1.clearAllHeartbeatTimers())
	unheard := s1.unheardNodes()
	must.True(t, unheard(beats.ID)) // the timers are not set up yet

	_, err := s1.resetHeartbeatTimer(early.ID)
	must.NoError(t, err)
	must.NoError(t, s1.initializeHeartbeatTimers())
	want := func(nodes ...*structs.Node) {
		t.Helper()
		unheard := s1.unheardNodes()
		for _, node := range []*structs.Node{beats, registers, expires, purged, early, down} {
			must.Eq(t, slices.Contains(nodes, node), unheard != nil && unheard(node.ID))
		}
	}
	want(beats, registers, expires, purged)
	_, err = s1.resetHeartbeatTimer(beats.ID)
	must.NoError(t, err)
	want(registers, expires, purged)
	must.NoError(t, s1.RPC("Node.Register", &structs.NodeRegisterRequest{Node: registers.Copy(),
		WriteRequest: structs.WriteRequest{Region: "global"}}, &structs.NodeUpdateResponse{}))
	want(expires, purged)
	s1.invalidateHeartbeat(expires.ID)
	node, err := s1.State().NodeByID(nil, expires.ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeStatusDown, node.Status)
	want(purged)
	must.NoError(t, s1.clearHeartbeatTimer(purged.ID))
	must.Nil(t, s1.unheardNodes())
}

// serverB lets a benchmark start a server.
type serverB struct{ *testing.B }

func (serverB) Parallel() {}

// BenchmarkHeartbeat_NewLeader is what the heartbeats of a large region cost a new leader.
func BenchmarkHeartbeat_NewLeader(b *testing.B) {
	const nodes = 10_000
	s1, cleanupS1 := TestServer(serverB{b}, nil)
	defer cleanupS1()
	testutil.WaitForLeader(b, s1.RPC)
	var ids []string
	for i := range nodes {
		node := mock.Node()
		must.NoError(b, s1.State().UpsertNode(structs.MsgTypeTestSetup, 1000+uint64(i), node))
		ids = append(ids, node.ID)
	}
	b.Run("set up the timers", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			must.NoError(b, s1.clearAllHeartbeatTimers())
			must.NoError(b, s1.initializeHeartbeatTimers())
		}
	})
	b.Run("a heartbeat", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			_, err := s1.resetHeartbeatTimer(ids[i%nodes])
			must.NoError(b, err)
		}
	})
	b.Run("ask for the nodes that were not heard of", func(b *testing.B) {
		must.NoError(b, s1.clearAllHeartbeatTimers())
		must.NoError(b, s1.initializeHeartbeatTimers())
		b.ReportAllocs()
		for b.Loop() {
			must.True(b, s1.unheardNodes()(ids[0]))
		}
	})
}
