// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/raftwatch"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// hangingStore is a Raft store on a disk that does not answer once hang is set,
// until free is closed.
type hangingStore struct {
	raftLogStore
	hang atomic.Bool
	hung chan struct{} // gets a value for each write that hangs
	free chan struct{}
}

func (s *hangingStore) StoreLog(log *raft.Log) error { return s.StoreLogs([]*raft.Log{log}) }

func (s *hangingStore) StoreLogs(logs []*raft.Log) error {
	if s.hang.Load() {
		s.hung <- struct{}{}
		<-s.free
	}
	return s.raftLogStore.StoreLogs(logs)
}

// stuckServer is a server with such a store, and with the ticks of the watch and
// the end of the process in the hands of the test.
type stuckServer struct {
	*Server
	store *hangingStore
	ticks chan time.Time
	ended chan string
}

// tick gives the server n ticks. A watch that has ended takes none.
func (s *stuckServer) tick(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case s.ticks <- time.Now():
		case <-time.After(10 * time.Second):
			t.Fatal("the watch takes no tick")
		}
	}
}

func stuckServers(t *testing.T) []*stuckServer {
	servers := make([]*stuckServer, 3)
	var plain []*Server
	for i := range servers {
		s := &stuckServer{
			store: &hangingStore{hung: make(chan struct{}, 100), free: make(chan struct{})},
			ticks: make(chan time.Time),
			ended: make(chan string, 10),
		}
		server, cleanup := TestServer(t, func(c *Config) {
			c.BootstrapExpect = len(servers)
			c.NumSchedulers = 0
			c.DevMode = false
			c.DataDir = t.TempDir()
			// Leaders change only when the test wants it, also on a busy machine.
			c.RaftConfig.HeartbeatTimeout = time.Second
			c.RaftConfig.ElectionTimeout = time.Second
			c.RaftConfig.LeaderLeaseTimeout = time.Second
			c.raftWatchTicks = s.ticks
			c.raftStoreWrap = func(store raftLogStore) raftLogStore {
				s.store.raftLogStore = store
				return s.store
			}
			c.EndProcess = func(reason string) { s.ended <- reason }
		})
		t.Cleanup(cleanup)
		t.Cleanup(func() { close(s.store.free) }) // before the shutdown, which waits for Raft
		s.Server = server
		servers[i], plain = s, append(plain, server)
	}
	TestJoin(t, plain...)
	for _, s := range plain {
		testutil.WaitForLeader(t, s.RPC)
	}
	return servers
}

const stuckTicks = int(raftwatch.Limit / raftwatch.Tick)

// The disk of the leader hangs. It stays the leader until its process ends, and
// then the others elect one that takes writes.
func TestServer_LeaderWithStuckDisk(t *testing.T) {
	ci.Parallel(t)
	servers := stuckServers(t)
	plain := []*Server{servers[0].Server, servers[1].Server, servers[2].Server}
	first := waitForStableLeadership(t, plain)
	var leader *stuckServer
	var others []*stuckServer
	for _, s := range servers {
		if s.Server == first {
			leader = s
		} else {
			others = append(others, s)
		}
	}

	// A connection of a client, which must not stay open.
	conn, err := net.Dial("tcp", leader.config.RPCAddr.String())
	must.NoError(t, err)
	defer conn.Close()

	leader.store.hang.Store(true)
	leader.raft.Barrier(0) // a write that nobody waits for
	select {
	case <-leader.store.hung:
	case <-time.After(10 * time.Second):
		t.Fatal("no write reached the store")
	}

	// Raft does not notice it, for a few times the timeout of an election.
	leader.tick(t, stuckTicks)
	time.Sleep(4 * leader.config.RaftConfig.ElectionTimeout)
	must.True(t, leader.IsLeader())
	for _, s := range others {
		_, id := s.raft.LeaderWithID()
		must.Eq(t, raft.ServerID(leader.config.NodeID), id)
	}
	must.Zero(t, len(leader.ended))

	leader.tick(t, 1)
	select {
	case reason := <-leader.ended:
		must.StrContains(t, reason, "storing log entries")
	case <-time.After(10 * time.Second):
		t.Fatal("the process of the leader did not end")
	}

	// The process is still there, as with a thread that waits for the disk, but
	// its connections are not.
	must.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	_, err = io.Copy(io.Discard, conn)
	var timeout net.Error
	must.False(t, errors.As(err, &timeout) && timeout.Timeout(), must.Sprint("the connection is still open"))
	_, err = net.DialTimeout("tcp", leader.config.RPCAddr.String(), time.Second)
	must.Error(t, err)

	testutil.WaitForResult(func() (bool, error) {
		for _, s := range others {
			if s.IsLeader() {
				return true, s.raft.Barrier(5 * time.Second).Error()
			}
		}
		return false, errors.New("no other server is the leader")
	}, func(err error) { must.NoError(t, err) })
	must.Zero(t, len(leader.ended)) // once
	for _, s := range others {
		must.Zero(t, len(s.ended))
	}
}

// A follower whose disk hangs goes on.
func TestServer_FollowerWithStuckDisk(t *testing.T) {
	ci.Parallel(t)
	servers := stuckServers(t)
	plain := []*Server{servers[0].Server, servers[1].Server, servers[2].Server}
	leader := waitForStableLeadership(t, plain)
	i := 0
	for servers[i].Server == leader {
		i++
	}
	follower := servers[i]

	follower.store.hang.Store(true)
	must.NoError(t, leader.raft.Barrier(10*time.Second).Error())
	select {
	case <-follower.store.hung:
	case <-time.After(10 * time.Second):
		t.Fatal("no write reached the store")
	}
	follower.tick(t, 3*stuckTicks)
	must.Zero(t, len(follower.ended))
	conn, err := net.Dial("tcp", follower.config.RPCAddr.String())
	must.NoError(t, err)
	_ = conn.Close()
}

func TestNetwork_Abandon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n network
		var closed atomic.Int32
		free := make(chan struct{})
		defer close(free)
		n.onAbandon(func() { closed.Add(1) })
		n.onAbandon(func() { <-free }) // waits for the disk
		n.onAbandon(func() { closed.Add(1) })

		start := time.Now()
		n.abandon(abandonLimit)
		must.Eq(t, 2, closed.Load())
		must.Eq(t, abandonLimit, time.Since(start))

		// One that is added later, by a server that is just starting.
		n.onAbandon(func() { closed.Add(1) })
		synctest.Wait()
		must.Eq(t, 3, closed.Load())
	})
}

// recordConn is a connection that knows whether it is closed.
type recordConn struct {
	net.Conn
	closed atomic.Int32
}

func (c *recordConn) Close() error { c.closed.Add(1); return nil }

func TestConnSet(t *testing.T) {
	ci.Parallel(t)
	var set connSet
	gone, open, late := new(recordConn), new(recordConn), new(recordConn)
	conn, err := set.add(gone)
	must.NoError(t, err)
	must.NoError(t, conn.Close())
	must.MapEmpty(t, set.conns)
	_, err = set.add(open)
	must.NoError(t, err)

	set.closeAll()
	must.Eq(t, 1, gone.closed.Load())
	must.Eq(t, 1, open.closed.Load())
	_, err = set.add(late)
	must.ErrorIs(t, err, net.ErrClosed)
	must.Eq(t, 1, late.closed.Load())

	// The listener of a reload that comes too late.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	set.setListener(ln)
	_, err = ln.Accept()
	must.ErrorIs(t, err, net.ErrClosed)

	var other connSet
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if conn, err := other.add(new(recordConn)); err == nil {
				_ = conn.Close()
			}
		})
	}
	other.closeAll()
	wg.Wait()
}
