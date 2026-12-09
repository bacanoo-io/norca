// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/servers"
	"github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// newOriginTestClient is a client with only what the state origin and the
// handling of a node update response use: an in-memory state DB, no
// servers and no goroutines.
func newOriginTestClient(t *testing.T) *Client {
	t.Helper()
	logger := testlog.HCLogger(t)
	conf := config.DefaultConfig()
	conf.Node = mock.Node()
	conf.Logger = logger
	conf.AutoResync = true

	c := &Client{
		config:         conf,
		logger:         logger,
		allocs:         make(map[string]interfaces.AllocRunner),
		stateDB:        state.NewMemDB(logger),
		shutdownCh:     make(chan struct{}),
		taskGroupUsage: newTaskGroupUsageReporter(),
		resyncReplies:  make(chan resyncReply, 1),
	}
	c.servers = servers.New(logger, c.shutdownCh, c)
	return c
}

// addIndexedRunner puts a runner whose allocation has the given
// AllocModifyIndex into c.allocs.
func addIndexedRunner(c *Client, allocModifyIndex uint64) {
	alloc := mock.Alloc()
	alloc.AllocModifyIndex = allocModifyIndex
	c.allocLock.Lock()
	defer c.allocLock.Unlock()
	c.allocs[alloc.ID] = &emptyAllocRunner{alloc: alloc}
}

func TestClient_StateOriginIndex(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name         string
		runners      []uint64
		watcherIndex uint64
		want         uint64
	}{
		{name: "a runner above the watcher", runners: []uint64{50, 30}, watcherIndex: 40, want: 50},
		{name: "the watcher above every runner", runners: []uint64{30}, watcherIndex: 40, want: 40},
		{name: "no runners", watcherIndex: 40, want: 40},
		{name: "nothing seen", want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newOriginTestClient(t)
			must.NoError(t, c.setClusterLineage("lineage-a"))
			for _, index := range tc.runners {
				addIndexedRunner(c, index)
			}
			c.allocIndex.Store(tc.watcherIndex)

			got := c.stateOrigin()
			must.Eq(t, structs.StateOrigin{Lineage: "lineage-a", Index: tc.want, AutoResync: true}, *got)
		})
	}
}

func TestClient_LineageAdoptedOnlyWhenEmpty(t *testing.T) {
	ci.Parallel(t)

	sent := structs.StateOrigin{Index: 7, AutoResync: true}
	cases := []struct {
		name   string
		stored string
		resp   structs.NodeUpdateResponse
		want   string
	}{
		{
			name: "empty then set",
			resp: structs.NodeUpdateResponse{Lineage: "lineage-a"},
			want: "lineage-a",
		},
		{
			name:   "set then other",
			stored: "lineage-a",
			resp:   structs.NodeUpdateResponse{Lineage: "lineage-b"},
			want:   "lineage-a",
		},
		{
			name:   "set then none",
			stored: "lineage-a",
			want:   "lineage-a",
		},
		{
			name: "empty with a resync reply",
			resp: structs.NodeUpdateResponse{
				Lineage: "lineage-b",
				Resync:  &structs.NodeResyncReply{NodeID: "node", Lineage: "lineage-b", MarkIndex: 9},
			},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newOriginTestClient(t)
			if tc.stored != "" {
				must.NoError(t, c.stateDB.PutClusterLineage(tc.stored))
			}
			// The cache is filled before the response, as by a heartbeat.
			must.Eq(t, tc.stored, c.stateOrigin().Lineage)

			// No servers in the response: the origin is handled anyway.
			err := c.handleNodeUpdateResponse(tc.resp, sent)
			must.ErrorIs(t, err, noServersErr)

			stored, err := c.stateDB.GetClusterLineage()
			must.NoError(t, err)
			must.Eq(t, tc.want, stored, must.Sprint("stored lineage"))
			must.Eq(t, tc.want, c.stateOrigin().Lineage, must.Sprint("cached lineage"))
		})
	}
}

func TestClient_ResyncReplyOffered(t *testing.T) {
	ci.Parallel(t)

	c := newOriginTestClient(t)
	sent := structs.StateOrigin{Lineage: "lineage-a", Index: 70, AutoResync: true}
	first := &structs.NodeResyncReply{NodeID: "node", Reported: sent, Lineage: "lineage-b", MarkIndex: 9}
	second := &structs.NodeResyncReply{NodeID: "node", Reported: sent, Lineage: "lineage-b", MarkIndex: 10}

	_ = c.handleNodeUpdateResponse(structs.NodeUpdateResponse{Resync: first}, sent)

	// A full channel does not hold up the heartbeat: the reply is dropped.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.handleNodeUpdateResponse(structs.NodeUpdateResponse{Resync: second}, sent)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handleNodeUpdateResponse blocked on a full resync channel")
	}

	must.Eq(t, 1, len(c.resyncReplies))
	got := <-c.resyncReplies
	must.Eq(t, first, got.reply)
	must.Eq(t, sent, got.sent)
}

func TestClient_ReportsOriginAdoptsClusterLineage(t *testing.T) {
	ci.Parallel(t)

	s1, _, cleanupS1 := testServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = s1
		// A dev mode client stores nothing (NoopDB).
		c.StateDBFactory = func(logger hclog.Logger, _ string) (state.StateDB, error) {
			return state.NewMemDB(logger), nil
		}
	})
	defer cleanup()

	// The leader gives its lineage only to a node that reported an origin.
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			meta, err := s1.State().ClusterMetadata(nil)
			if err != nil {
				return err
			}
			if meta == nil || meta.Lineage == "" {
				return errors.New("the cluster has no lineage yet")
			}
			stored, err := c1.stateDB.GetClusterLineage()
			if err != nil {
				return err
			}
			if stored != meta.Lineage {
				return fmt.Errorf("the client stored lineage %q, the cluster has %q", stored, meta.Lineage)
			}
			return nil
		}),
		wait.Timeout(20*time.Second),
		wait.Gap(50*time.Millisecond),
	))
}

// originCheckingHandler passes the client's RPCs to a server and checks
// that Node.Register and Node.UpdateStatus carry an origin and are sent
// while the client holds originLock.
type originCheckingHandler struct {
	server     config.RPCHandler
	client     atomic.Pointer[Client]
	registers  atomic.Int32
	heartbeats atomic.Int32
	failures   atomic.Int32
}

func (h *originCheckingHandler) RPC(method string, args, reply any) error {
	var origin *structs.StateOrigin
	switch method {
	case "Node.Register":
		origin = args.(*structs.NodeRegisterRequest).Origin
		h.registers.Add(1)
	case "Node.UpdateStatus":
		origin = args.(*structs.NodeUpdateStatusRequest).Origin
		h.heartbeats.Add(1)
	default:
		return h.server.RPC(method, args, reply)
	}
	if origin == nil {
		h.failures.Add(1)
	}
	if c := h.client.Load(); c != nil && c.originLock.TryLock() {
		c.originLock.Unlock()
		h.failures.Add(1)
	}
	return h.server.RPC(method, args, reply)
}

func TestClient_OriginSentUnderOriginLock(t *testing.T) {
	ci.Parallel(t)

	s1, _, cleanupS1 := testServer(t, func(c *norca.Config) {
		c.MinHeartbeatTTL = 50 * time.Millisecond
	})
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	h := &originCheckingHandler{server: s1}
	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = h
	})
	defer cleanup()
	h.client.Store(c1)

	// A registration is triggered by hand: the first one may have run
	// before the handler knew the client.
	must.NoError(t, c1.registerNode(c1.secretNodeID()))
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return h.heartbeats.Load() >= 3 }),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))
	must.Positive(t, h.registers.Load())
	must.Eq(t, 0, h.failures.Load(), must.Sprint("a request without an origin or sent without originLock"))
}

func TestClient_StopAllocWatcherRestartsConsistent(t *testing.T) {
	ci.Parallel(t)

	s1, _, cleanupS1 := testServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = s1
		c.AllocRunnerFactory = newEmptyAllocRunnerFunc
	})
	defer cleanup()
	waitTilNodeReady(c1, t)

	// The first watcher has an answer: its next query is a blocking,
	// stale-allowed one above index 0.
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return c1.allocIndex.Load() > 0 }),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))

	first := make(chan structs.NodeSpecificRequest, 1)
	c1.allocWatcherLock.Lock()
	c1.watcherFirstQuery = func(req structs.NodeSpecificRequest) { first <- req }
	c1.allocWatcherLock.Unlock()

	// The watcher waits in a blocking query; stopping does not wait for it.
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		c1.stopAllocWatcher()
	}()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("stopAllocWatcher waited for the blocking query")
	}

	c1.startAllocWatcher()
	select {
	case req := <-first:
		must.False(t, req.AllowStale, must.Sprint("the first query after a restart is consistent"))
		must.Eq(t, 0, req.MinQueryIndex)
	case <-time.After(10 * time.Second):
		t.Fatal("the restarted watcher sent no query")
	}

	// The restarted watcher's updates are applied.
	job := mock.Job()
	alloc := mock.Alloc()
	alloc.JobID = job.ID
	alloc.Job = job
	alloc.NodeID = c1.NodeID()
	store := s1.State()
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc}))
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			_, err := c1.getAllocRunner(alloc.ID)
			return err == nil
		}),
		wait.Timeout(20*time.Second),
		wait.Gap(50*time.Millisecond),
	))
}

func TestPendingClientUpdates_Suspend(t *testing.T) {
	ci.Parallel(t)

	c := &Client{
		allocs:             make(map[string]interfaces.AllocRunner),
		serversContactedCh: make(chan struct{}),
	}
	close(c.serversContactedCh)
	const tick = 5 // a tick that sends typical updates too

	p := newPendingClientUpdates()
	p.add(&structs.Allocation{ID: "queued"})

	p.suspend()
	must.SliceEmpty(t, p.nextBatch(c, tick), must.Sprint("suspend drops the queued updates"))

	p.add(&structs.Allocation{ID: "during"})
	p.restore([]*structs.Allocation{{ID: "failed-batch"}})
	must.SliceEmpty(t, p.nextBatch(c, tick), must.Sprint("nothing is queued while suspended"))

	p.resume()
	p.add(&structs.Allocation{ID: "after"})
	batch := p.nextBatch(c, tick)
	must.Len(t, 1, batch)
	must.Eq(t, "after", batch[0].ID)
}
