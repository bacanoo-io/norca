// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	trstate "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/servers"
	regMock "github.com/bacanoo-io/norca/norca/client/serviceregistration/mock"
	"github.com/bacanoo-io/norca/norca/client/state"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/command/agent/consul"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/catalog"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/singleton"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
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

// resyncStub plays the servers for the resyncer tests. It registers the
// node, serves the allocations it holds to the watcher, answers
// Node.GetNode with the registered node and the resync mark it holds, and
// records what the client sends.
type resyncStub struct {
	mu              sync.Mutex
	index           uint64
	allocs          map[string]*structs.Allocation
	node            *structs.Node
	mark            *structs.NodeResync
	getNodeErr      error
	registerErr     error
	clientAllocsErr error
	registers       int
	origins         []structs.StateOrigin
	getNodes        []structs.NodeSpecificRequest
	events          []*structs.NodeEvent
	heartbeats      []structs.NodeUpdateStatusRequest

	// answerMark makes the stub answer as the leader does while a mark is
	// open: a registration or heartbeat with another lineage gets the
	// resync reply, and the registration with the mark's lineage completes
	// the resync (the mark is cleared and the lost allocations go).
	answerMark bool

	// failedAllocs counts the Node.GetClientAllocs calls answered with
	// clientAllocsErr.
	failedAllocs atomic.Int32

	// watchedWithMark counts the Node.GetClientAllocs calls that started
	// while a mark was open; markReplies the resync replies the stub sent.
	watchedWithMark atomic.Int32
	markReplies     atomic.Int32

	// updates counts the Node.UpdateAlloc calls; lateUpdates those that
	// started while stopped was set.
	updates     atomic.Int32
	lateUpdates atomic.Int32
	stopped     atomic.Bool
}

func newResyncStub() *resyncStub {
	return &resyncStub{index: 1, allocs: make(map[string]*structs.Allocation)}
}

// resyncStubResponse is the stub's answer to a registration or heartbeat.
func resyncStubResponse() structs.NodeUpdateResponse {
	return structs.NodeUpdateResponse{
		HeartbeatTTL: 5 * time.Second,
		NumNodes:     1,
		Servers: []*structs.NodeServerInfo{
			{RPCAdvertiseAddr: "127.0.0.1:4647", Datacenter: "dc1"},
		},
	}
}

func (s *resyncStub) RPC(method string, args, reply any) error {
	switch method {
	case "Node.Register":
		req := args.(*structs.NodeRegisterRequest)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.registers++
		if req.Origin != nil {
			s.origins = append(s.origins, *req.Origin)
		}
		if s.registerErr != nil {
			return s.registerErr
		}
		s.node = req.Node.Copy()
		resp := resyncStubResponse()
		if s.answerMark && s.mark != nil && req.Origin != nil {
			if req.Origin.Lineage == s.mark.Lineage {
				s.mark = nil
				s.allocs = make(map[string]*structs.Allocation)
				s.index++
			} else {
				resp.Resync = s.markReplyLocked(req.Node.ID, *req.Origin)
			}
		}
		*reply.(*structs.NodeUpdateResponse) = resp
	case "Node.UpdateStatus":
		req := args.(*structs.NodeUpdateStatusRequest)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.heartbeats = append(s.heartbeats, *req)
		resp := resyncStubResponse()
		if s.answerMark && s.mark != nil && req.Origin != nil && req.Origin.Lineage != s.mark.Lineage {
			resp.Resync = s.markReplyLocked(req.NodeID, *req.Origin)
		}
		*reply.(*structs.NodeUpdateResponse) = resp
	case "Node.GetClientAllocs":
		return s.clientAllocs(args.(*structs.NodeSpecificRequest), reply.(*structs.NodeClientAllocsResponse))
	case "Alloc.GetAllocs":
		req := args.(*structs.AllocsGetRequest)
		resp := reply.(*structs.AllocsGetResponse)
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, id := range req.AllocIDs {
			if alloc, ok := s.allocs[id]; ok {
				resp.Allocs = append(resp.Allocs, alloc.Copy())
			}
		}
		resp.Index = s.index
	case "Node.UpdateAlloc":
		s.updates.Add(1)
		if s.stopped.Load() {
			s.lateUpdates.Add(1)
		}
	case "Node.EmitEvents":
		req := args.(*structs.EmitNodeEventsRequest)
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, events := range req.NodeEvents {
			s.events = append(s.events, events...)
		}
	case "Node.GetNode":
		req := args.(*structs.NodeSpecificRequest)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.getNodes = append(s.getNodes, *req)
		if s.getNodeErr != nil {
			return s.getNodeErr
		}
		resp := reply.(*structs.SingleNodeResponse)
		if s.node != nil {
			node := s.node.Copy()
			node.Resync = s.mark.Copy()
			resp.Node = node
		}
		resp.Index = s.index
	}
	return nil
}

// clientAllocs answers the watcher's blocking query: at once when the
// stub's index is above the request's, otherwise after a short wait with
// the same index (the client asks again).
func (s *resyncStub) clientAllocs(req *structs.NodeSpecificRequest, resp *structs.NodeClientAllocsResponse) error {
	s.mu.Lock()
	if s.mark != nil {
		s.watchedWithMark.Add(1)
	}
	s.mu.Unlock()

	deadline := time.Now().Add(200 * time.Millisecond)
	for {
		s.mu.Lock()
		if err := s.clientAllocsErr; err != nil {
			s.mu.Unlock()
			s.failedAllocs.Add(1)
			return err
		}
		if s.index > req.MinQueryIndex || !time.Now().Before(deadline) {
			resp.Allocs = make(map[string]uint64, len(s.allocs))
			for id, alloc := range s.allocs {
				resp.Allocs[id] = alloc.AllocModifyIndex
			}
			resp.Index = s.index
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
}

// setAllocs makes allocs the node's allocations at a new index.
func (s *resyncStub) setAllocs(allocs ...*structs.Allocation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.index++
	s.allocs = make(map[string]*structs.Allocation, len(allocs))
	for _, alloc := range allocs {
		alloc = alloc.Copy()
		alloc.AllocModifyIndex = s.index
		s.allocs[alloc.ID] = alloc
	}
}

// markReplyLocked is the leader's reply from the open mark to a request of
// nodeID that reported origin; s.mu is held.
func (s *resyncStub) markReplyLocked(nodeID string, origin structs.StateOrigin) *structs.NodeResyncReply {
	s.markReplies.Add(1)
	return &structs.NodeResyncReply{
		NodeID:    nodeID,
		Reported:  origin,
		Lineage:   s.mark.Lineage,
		MarkIndex: s.mark.RequestedIndex,
	}
}

// markResync opens a resync mark of the client's node into lineage and
// returns the leader's reply to the client's current origin.
func (s *resyncStub) markResync(c *Client, lineage string, markIndex uint64) *structs.NodeResyncReply {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mark = &structs.NodeResync{
		Lineage:        lineage,
		RequestedIndex: markIndex,
		Reason:         structs.NodeResyncReasonLineage,
	}
	if s.node == nil {
		// A client without the registration loop.
		s.node = c.Node().Copy()
	}
	return &structs.NodeResyncReply{
		NodeID:    c.NodeID(),
		Reported:  *c.stateOrigin(),
		Lineage:   lineage,
		MarkIndex: markIndex,
	}
}

func (s *resyncStub) registerCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registers
}

func (s *resyncStub) registeredOrigins() []structs.StateOrigin {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.origins)
}

// lastHeartbeat is the last Node.UpdateStatus request the stub got.
func (s *resyncStub) lastHeartbeat(t *testing.T) structs.NodeUpdateStatusRequest {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	must.SliceNotEmpty(t, s.heartbeats)
	return s.heartbeats[len(s.heartbeats)-1]
}

func (s *resyncStub) getNodeRequests() []structs.NodeSpecificRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.getNodes)
}

func (s *resyncStub) nodeEvents() []*structs.NodeEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

// newResyncClient starts a client (not in dev mode, so its state persists)
// on the stub and waits until it registered. opts change its configuration
// further.
func newResyncClient(t *testing.T, stub *resyncStub, factory config.AllocRunnerFactory, opts ...func(*config.Config)) *Client {
	t.Helper()
	c, cleanup := TestClient(t, func(conf *config.Config) {
		conf.DevMode = false
		conf.AutoResync = true
		conf.RPCHandler = stub
		if factory != nil {
			conf.AllocRunnerFactory = factory
		}
		for _, opt := range opts {
			opt(conf)
		}
	})
	t.Cleanup(func() { must.NoError(t, cleanup()) })
	waitTilNodeReady(c, t)
	return c
}

func TestClient_StopAllocWatcherWhileReregistering(t *testing.T) {
	ci.Parallel(t)

	stub := newResyncStub()
	c := newResyncClient(t, stub, newEmptyAllocRunnerFunc)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return c.allocIndex.Load() > 0 }),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))

	// The servers lost the node's secret and refuse its registration: the
	// watcher registers again and retries for as long as that lasts.
	stub.mu.Lock()
	stub.registerErr = errors.New("stub: registration refused")
	stub.clientAllocsErr = errors.New("node secret ID does not match")
	registers := stub.registers
	stub.mu.Unlock()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			return stub.failedAllocs.Load() > 0 && stub.registerCount() > registers
		}),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		c.stopAllocWatcher()
	}()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("stopAllocWatcher waited for the watcher's registration retries")
	}
}

// resyncFakeRunner is an alloc runner without tasks that counts its
// destroys. With a gate, a destroy completes only once the gate is closed;
// with a restoreGate, so does Restore.
type resyncFakeRunner struct {
	*emptyAllocRunner
	gate        <-chan struct{}
	restoreGate <-chan struct{}
	restoring   *atomic.Int32
	destroys    atomic.Int32
	once        sync.Once
	destroyed   chan struct{}
}

func (ar *resyncFakeRunner) Restore() error {
	if ar.restoring != nil {
		ar.restoring.Add(1)
	}
	if ar.restoreGate != nil {
		<-ar.restoreGate
	}
	return nil
}

func newResyncFakeRunner(conf *config.AllocRunnerConfig, gate <-chan struct{}) *resyncFakeRunner {
	empty, _ := newEmptyAllocRunnerFunc(conf)
	return &resyncFakeRunner{
		emptyAllocRunner: empty.(*emptyAllocRunner),
		gate:             gate,
		destroyed:        make(chan struct{}),
	}
}

func (ar *resyncFakeRunner) Run() {
	ar.allocLock.Lock()
	ar.alloc.ClientStatus = structs.AllocClientStatusRunning
	ar.allocState.ClientStatus = structs.AllocClientStatusRunning
	alloc := ar.alloc.Copy()
	ar.allocLock.Unlock()
	ar.c.AllocStateUpdated(alloc)
}

func (ar *resyncFakeRunner) Destroy() {
	ar.destroys.Add(1)
	ar.once.Do(func() {
		go func() {
			if ar.gate != nil {
				<-ar.gate
			}
			close(ar.destroyed)
		}()
	})
}

func (ar *resyncFakeRunner) DestroyCh() <-chan struct{} { return ar.destroyed }

func (ar *resyncFakeRunner) IsDestroyed() bool {
	select {
	case <-ar.destroyed:
		return true
	default:
		return false
	}
}

// resyncFakeRunners is an alloc runner factory of resyncFakeRunners that
// share a gate and a restore gate (nil: none); restoring counts the
// restores begun.
type resyncFakeRunners struct {
	gate        chan struct{}
	restoreGate chan struct{}
	restoring   atomic.Int32
	mu          sync.Mutex
	runners     map[string]*resyncFakeRunner
}

func (f *resyncFakeRunners) factory(conf *config.AllocRunnerConfig) (interfaces.AllocRunner, error) {
	ar := newResyncFakeRunner(conf, f.gate)
	ar.restoreGate = f.restoreGate
	ar.restoring = &f.restoring
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runners == nil {
		f.runners = make(map[string]*resyncFakeRunner)
	}
	f.runners[conf.Alloc.ID] = ar
	return ar, nil
}

func (f *resyncFakeRunners) get(allocID string) *resyncFakeRunner {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runners[allocID]
}

// destroyOrder wraps real alloc runners and records, when a runner is told
// to destroy the first time, which of the others were destroyed already.
type destroyOrder struct {
	mu      sync.Mutex
	runners map[string]interfaces.AllocRunner
	before  map[string][]string
}

func (o *destroyOrder) factory(conf *config.AllocRunnerConfig) (interfaces.AllocRunner, error) {
	ar, err := allocrunner.NewAllocRunner(conf)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.runners == nil {
		o.runners = make(map[string]interfaces.AllocRunner)
		o.before = make(map[string][]string)
	}
	o.runners[conf.Alloc.ID] = ar
	return &orderedRunner{AllocRunner: ar, order: o, allocID: conf.Alloc.ID}, nil
}

func (o *destroyOrder) destroying(allocID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.before[allocID]; ok {
		return
	}
	done := []string{}
	for other, ar := range o.runners {
		select {
		case <-ar.DestroyCh():
			done = append(done, other)
		default:
		}
	}
	slices.Sort(done)
	o.before[allocID] = done
}

// destroyedBefore is the allocations destroyed when allocID's runner was
// told to destroy; nil when it was not.
func (o *destroyOrder) destroyedBefore(allocID string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.before[allocID]
}

type orderedRunner struct {
	interfaces.AllocRunner
	order   *destroyOrder
	allocID string
}

func (r *orderedRunner) Destroy() {
	r.order.destroying(r.allocID)
	r.AllocRunner.Destroy()
}

// resyncTestAlloc is an allocation of a mock driver task on nodeID; with
// plugin set, the task provides a CSI node plugin.
func resyncTestAlloc(nodeID string, plugin bool) *structs.Allocation {
	job := mock.Job()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Services = nil
	task := job.TaskGroups[0].Tasks[0]
	task.Driver = "mock_driver"
	task.Config = map[string]any{"run_for": "10m"}
	task.Services = nil
	if plugin {
		task.CSIPluginConfig = &structs.TaskCSIPluginConfig{
			ID:            "resync-plugin",
			Type:          structs.CSIPluginTypeNode,
			MountDir:      "/csi",
			HealthTimeout: 10 * time.Minute,
		}
	}
	alloc := mock.Alloc()
	alloc.Job = job
	alloc.JobID = job.ID
	alloc.NodeID = nodeID
	return alloc
}

// waitAllocsRunning waits until the client runs the allocations.
func waitAllocsRunning(t *testing.T, c *Client, allocIDs ...string) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			for _, id := range allocIDs {
				ar, err := c.getAllocRunner(id)
				if err != nil {
					return err
				}
				if status := ar.AllocState().ClientStatus; status != structs.AllocClientStatusRunning {
					return fmt.Errorf("allocation %s is %q", id, status)
				}
			}
			return nil
		}),
		wait.Timeout(30*time.Second),
		wait.Gap(50*time.Millisecond),
	))
}

// newResyncTestClient is a client without goroutines (newOriginTestClient)
// on the stub, registered, with a resyncer and one fake runner. The
// procedure cannot run on it: the tests that use it check the steps before.
func newResyncTestClient(t *testing.T, stub *resyncStub, autoResync bool) (*Client, *resyncFakeRunner) {
	t.Helper()
	c := newOriginTestClient(t)
	c.config.AutoResync = autoResync
	c.config.RPCHandler = stub
	c.registeredCh = make(chan struct{})
	close(c.registeredCh)
	c.resyncer = newResyncer(c)

	alloc := mock.Alloc()
	alloc.NodeID = c.NodeID()
	ar := newResyncFakeRunner(&config.AllocRunnerConfig{Alloc: alloc}, nil)
	c.allocs[alloc.ID] = ar
	return c, ar
}

func TestResyncer_Procedure(t *testing.T) {
	ci.Parallel(t)

	stub := newResyncStub()
	order := &destroyOrder{}
	c := newResyncClient(t, stub, order.factory)

	plain := resyncTestAlloc(c.NodeID(), false)
	plugin := resyncTestAlloc(c.NodeID(), true)
	stub.setAllocs(plain, plugin)
	waitAllocsRunning(t, c, plain.ID, plugin.ID)

	// What the resync keeps.
	meta := map[string]*string{"rack": pointer.Of("r1")}
	must.NoError(t, c.stateDB.PutNodeMeta(meta))
	driverState, err := c.stateDB.GetDriverPluginState()
	must.NoError(t, err)
	deviceState, err := c.stateDB.GetDevicePluginState()
	must.NoError(t, err)
	clientID, err := os.ReadFile(filepath.Join(c.GetConfig().StateDir, "client-id"))
	must.NoError(t, err)
	secretID, err := os.ReadFile(filepath.Join(c.GetConfig().StateDir, "secret-id"))
	must.NoError(t, err)

	// A leftover in the alloc dir.
	allocDir := c.GetConfig().AllocDir
	must.NoError(t, os.MkdirAll(filepath.Join(allocDir, "leftover", "local"), 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(allocDir, "leftover", "local", "file"), []byte("x"), 0o644))
	ids := c.GetConfig().DynamicIDs
	must.NoError(t, ids.Assign("leftover", "local"))

	first := make(chan structs.NodeSpecificRequest, 1)
	c.allocWatcherLock.Lock()
	c.watcherFirstQuery = func(req structs.NodeSpecificRequest) {
		select {
		case first <- req:
		default:
		}
	}
	c.allocWatcherLock.Unlock()

	r := c.resyncer
	var indexAtResume atomic.Int64
	indexAtResume.Store(-1)
	r.afterStop = func() {
		// The servers marked the allocations lost; the stopped watcher
		// does not see them go.
		stub.setAllocs()
	}
	r.beforeResume = func() { indexAtResume.Store(int64(c.allocIndex.Load())) }

	reply := stub.markResync(c, "lineage-b", 77)
	sent := reply.Reported
	r.handle(reply, &sent)

	must.Eq(t, []string{}, order.destroyedBefore(plain.ID), must.Sprint("the plain allocation is destroyed first"))
	must.Eq(t, []string{plain.ID}, order.destroyedBefore(plugin.ID),
		must.Sprint("the plugin allocation is destroyed after the plain one stopped"))

	// The confirmation read is a consistent one with the node's secret.
	getNodes := stub.getNodeRequests()
	must.Len(t, 1, getNodes)
	must.False(t, getNodes[0].AllowStale)
	must.True(t, getNodes[0].Consistent)
	must.Eq(t, c.secretNodeID(), getNodes[0].AuthToken)

	allocs, allocErrs, err := c.stateDB.GetAllAllocations()
	must.NoError(t, err)
	must.SliceEmpty(t, allocs)
	must.MapEmpty(t, allocErrs)
	must.MapEmpty(t, c.getAllocRunners())

	gotMeta, err := c.stateDB.GetNodeMeta()
	must.NoError(t, err)
	must.Eq(t, meta, gotMeta)
	gotDriverState, err := c.stateDB.GetDriverPluginState()
	must.NoError(t, err)
	must.Eq(t, driverState, gotDriverState)
	gotDeviceState, err := c.stateDB.GetDevicePluginState()
	must.NoError(t, err)
	must.Eq(t, deviceState, gotDeviceState)
	gotClientID, err := os.ReadFile(filepath.Join(c.GetConfig().StateDir, "client-id"))
	must.NoError(t, err)
	must.Eq(t, clientID, gotClientID)
	gotSecretID, err := os.ReadFile(filepath.Join(c.GetConfig().StateDir, "secret-id"))
	must.NoError(t, err)
	must.Eq(t, secretID, gotSecretID)

	entries, err := os.ReadDir(allocDir)
	must.NoError(t, err)
	must.SliceEmpty(t, entries, must.Sprint("the alloc dir is emptied"))
	must.False(t, ids.Has("leftover"), must.Sprint("the users of its files are free"))

	must.Eq(t, 0, indexAtResume.Load(), must.Sprint("the watcher's index is reset"))
	lineage, err := c.stateDB.GetClusterLineage()
	must.NoError(t, err)
	must.Eq(t, "lineage-b", lineage)
	pending, err := c.stateDB.GetResyncPending()
	must.NoError(t, err)
	must.Nil(t, pending)
	last, err := c.stateDB.GetLastResync()
	must.NoError(t, err)
	must.NotNil(t, last)
	must.Eq(t, "lineage-b", last.Lineage)
	must.Less(t, time.Minute, time.Since(last.At))

	origins := stub.registeredOrigins()
	must.Eq(t, structs.StateOrigin{Lineage: "lineage-b", Index: 0, AutoResync: true}, origins[len(origins)-1],
		must.Sprint("the client registers with the new lineage from index 0"))

	select {
	case req := <-first:
		must.False(t, req.AllowStale, must.Sprint("the restarted watcher's first query is consistent"))
		must.Eq(t, 0, req.MinQueryIndex)
	case <-time.After(10 * time.Second):
		t.Fatal("the watcher was not started again")
	}
}

// TestResyncer_HeartbeatsBeforeRegisterReportMarkedOrigin checks review M2:
// until the registration with the new history, a heartbeat in the middle of
// the procedure reports the origin the open mark covers, so the leader
// answers it from the mark and commits no second one. The allocation state
// in memory is reset only together with that registration.
func TestResyncer_HeartbeatsBeforeRegisterReportMarkedOrigin(t *testing.T) {
	ci.Parallel(t)

	stub := newResyncStub()
	runners := &resyncFakeRunners{}
	c := newResyncClient(t, stub, runners.factory)
	alloc := resyncTestAlloc(c.NodeID(), false)
	stub.setAllocs(alloc)
	waitAllocsRunning(t, c, alloc.ID)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return c.allocIndex.Load() > 0 }),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))

	reply := stub.markResync(c, "lineage-b", 77)
	sent := reply.Reported
	must.Positive(t, sent.Index)

	heartbeatAt := func(step string) {
		must.NoError(t, c.updateNodeStatus(), must.Sprint(step))
		hb := stub.lastHeartbeat(t)
		must.Eq(t, sent, *hb.Origin, must.Sprintf("a heartbeat %s reports the marked origin", step))
	}
	r := c.resyncer
	r.afterStop = func() {
		// The servers marked the allocation lost; the stopped watcher does
		// not see it go.
		stub.setAllocs()
		heartbeatAt("after step 4")
	}
	r.beforeRegister = func() { heartbeatAt("before step 8") }

	r.handle(reply, &sent)

	must.NoError(t, c.updateNodeStatus())
	must.Eq(t, "lineage-b", stub.lastHeartbeat(t).Origin.Lineage,
		must.Sprint("after the resync the heartbeat reports the new history"))
}

// TestResyncer_HeartbeatReportsCompletedResync checks the client side of
// the completion through a heartbeat (review I1): no heartbeat in the middle
// of the procedure reports a completed resync, even with an earlier resync
// into the same history in the state DB; once the procedure ended, every
// heartbeat reports the new history, so that a leader completes the open
// mark even when the completing registration reached one that did not
// decide.
func TestResyncer_HeartbeatReportsCompletedResync(t *testing.T) {
	ci.Parallel(t)

	stub := newResyncStub()
	runners := &resyncFakeRunners{}
	c := newResyncClient(t, stub, runners.factory)
	alloc := resyncTestAlloc(c.NodeID(), false)
	stub.setAllocs(alloc)
	waitAllocsRunning(t, c, alloc.ID)

	// An earlier resync into the same history (the state DB has no record
	// of it, so the 10-minute window does not refuse this one).
	r := c.resyncer
	r.setResynced("lineage-b")
	must.NoError(t, c.updateNodeStatus())
	must.Eq(t, "lineage-b", stub.lastHeartbeat(t).Resynced, must.Sprint("the earlier resync is reported"))

	reply := stub.markResync(c, "lineage-b", 77)
	sent := reply.Reported

	heartbeatAt := func(step string) {
		must.NoError(t, c.updateNodeStatus(), must.Sprint(step))
		must.Eq(t, "", stub.lastHeartbeat(t).Resynced, must.Sprintf("a heartbeat %s reports no completed resync", step))
	}
	r.afterStop = func() {
		stub.setAllocs()
		heartbeatAt("after step 4")
	}
	r.beforeRegister = func() { heartbeatAt("before step 8") }
	r.beforeResume = func() { heartbeatAt("before step 9 ends") }

	r.handle(reply, &sent)

	must.NoError(t, c.updateNodeStatus())
	must.Eq(t, "lineage-b", stub.lastHeartbeat(t).Resynced, must.Sprint("after the resync"))
}

// TestResyncer_CompletedLineage checks what a heartbeat reports as the
// completed resync: the state DB's last resync, nothing while a procedure
// runs or a resumed one is pending, nothing without a resyncer.
func TestResyncer_CompletedLineage(t *testing.T) {
	ci.Parallel(t)

	var none *resyncer
	must.Eq(t, "", none.completedLineage())

	cases := []struct {
		name    string
		last    *cstructs.LastResync
		pending *cstructs.ResyncPending
		running bool
		want    string
	}{
		{name: "never resynced"},
		{name: "resynced", last: &cstructs.LastResync{Lineage: "lineage-a", At: time.Now()}, want: "lineage-a"},
		{name: "a resumed resync is pending", last: &cstructs.LastResync{Lineage: "lineage-a", At: time.Now()},
			pending: &cstructs.ResyncPending{Lineage: "lineage-a", MarkIndex: 9, StartedAt: time.Now()}},
		{name: "a resync runs", last: &cstructs.LastResync{Lineage: "lineage-a", At: time.Now()}, running: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newOriginTestClient(t)
			c.resyncer = newResyncer(c)
			if tc.last != nil {
				must.NoError(t, c.stateDB.PutLastResync(tc.last))
			}
			if tc.pending != nil {
				must.NoError(t, c.stateDB.PutResyncPending(tc.pending))
			}
			c.resyncer.running = tc.running
			must.Eq(t, tc.want, c.resyncer.completedLineage())
		})
	}
}

// TestResyncer_ManualProcedureText checks that the manual procedure the
// client logs with auto_resync false keeps the step that makes removing the
// alloc dir safe (review I3): a stopped agent leaves the alloc-dir mounts in
// place, and removing the alloc dir through them deletes host volume data.
func TestResyncer_ManualProcedureText(t *testing.T) {
	ci.Parallel(t)
	text := resyncManualProcedure
	stop := strings.Index(text, "stop the agent")
	unmount := strings.Index(text, "restart the host (or stop the tasks and unmount the alloc-dir mounts)")
	remove := strings.Index(text, "remove the client state")
	must.Positive(t, stop)
	must.Greater(t, stop, unmount, must.Sprint("the host restart or unmount step after stopping the agent"))
	must.Greater(t, unmount, remove, must.Sprint("the client state and alloc dir removed after the unmount step"))
}

func TestResyncer_NoAllocUpdatesAfterStop(t *testing.T) {
	ci.Parallel(t)

	stub := newResyncStub()
	c := newResyncClient(t, stub, nil)
	alloc := resyncTestAlloc(c.NodeID(), false)
	stub.setAllocs(alloc)
	waitAllocsRunning(t, c, alloc.ID)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return stub.updates.Load() > 0 }),
		wait.Timeout(20*time.Second),
		wait.Gap(50*time.Millisecond),
	))

	// From the moment step 4 returned, no Node.UpdateAlloc call may start:
	// the destroyed runners' updates are dropped. A batch the sync loop took
	// before the suspend may still be in flight and complete; the servers
	// drop it for the allocations the mark made lost. After the resync the
	// client has no allocations, so nothing is sent at all.
	r := c.resyncer
	r.afterStop = func() {
		stub.setAllocs()
		stub.stopped.Store(true)
	}

	reply := stub.markResync(c, "lineage-b", 77)
	sent := reply.Reported
	r.handle(reply, &sent)

	pending, err := c.stateDB.GetResyncPending()
	must.NoError(t, err)
	must.Nil(t, pending, must.Sprint("the resync completed"))

	// An update queued meanwhile would be sent within a few sync intervals.
	time.Sleep(5 * allocSyncIntv)
	must.Eq(t, 0, stub.lateUpdates.Load())
}

func TestResyncer_WrongNodeOrEchoIgnored(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		mutate func(*structs.NodeResyncReply)
	}{
		{name: "another node", mutate: func(r *structs.NodeResyncReply) { r.NodeID = "another-node" }},
		{name: "another lineage echoed", mutate: func(r *structs.NodeResyncReply) { r.Reported.Lineage = "lineage-x" }},
		{name: "another index echoed", mutate: func(r *structs.NodeResyncReply) { r.Reported.Index++ }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newResyncStub()
			c, runner := newResyncTestClient(t, stub, true)

			reply := stub.markResync(c, "lineage-b", 77)
			sent := reply.Reported
			tc.mutate(reply)
			c.resyncer.handle(reply, &sent)

			must.SliceEmpty(t, stub.getNodeRequests(), must.Sprint("no confirmation read"))
			must.Eq(t, 0, runner.destroys.Load())
			pending, err := c.stateDB.GetResyncPending()
			must.NoError(t, err)
			must.Nil(t, pending)
		})
	}
}

func TestResyncer_ConfirmationMismatchDoesNotStart(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name  string
		setup func(*resyncStub)
	}{
		{name: "no open mark", setup: func(s *resyncStub) { s.mark = nil }},
		{name: "another mark", setup: func(s *resyncStub) { s.mark.RequestedIndex = 78 }},
		{name: "another lineage", setup: func(s *resyncStub) { s.mark.Lineage = "lineage-c" }},
		{name: "a manual mark", setup: func(s *resyncStub) { s.mark.Manual = true }},
		{name: "the read fails", setup: func(s *resyncStub) { s.getNodeErr = errors.New("stub: no leader") }},
		{name: "the node is unknown", setup: func(s *resyncStub) { s.node = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newResyncStub()
			c, runner := newResyncTestClient(t, stub, true)

			reply := stub.markResync(c, "lineage-b", 77)
			sent := reply.Reported
			stub.mu.Lock()
			tc.setup(stub)
			stub.mu.Unlock()
			c.resyncer.handle(reply, &sent)

			must.Len(t, 1, stub.getNodeRequests())
			must.Eq(t, 0, runner.destroys.Load())
			pending, err := c.stateDB.GetResyncPending()
			must.NoError(t, err)
			must.Nil(t, pending)
		})
	}
}

func TestResyncer_RepeatedReplySameMark(t *testing.T) {
	ci.Parallel(t)

	stub := newResyncStub()
	runners := &resyncFakeRunners{}
	c := newResyncClient(t, stub, runners.factory)
	alloc := resyncTestAlloc(c.NodeID(), false)
	stub.setAllocs(alloc)
	waitAllocsRunning(t, c, alloc.ID)

	r := c.resyncer
	r.afterStop = func() { stub.setAllocs() }
	reply := stub.markResync(c, "lineage-b", 77)
	sent := reply.Reported
	r.handle(reply, &sent)
	// The same mark again, as a heartbeat sent before the end brings it.
	r.handle(reply, &sent)

	must.Len(t, 1, stub.getNodeRequests(), must.Sprint("one confirmation read"))
	must.Eq(t, 1, runners.get(alloc.ID).destroys.Load())
	resynced := 0
	for _, origin := range stub.registeredOrigins() {
		if origin.Lineage == "lineage-b" {
			resynced++
		}
	}
	must.Eq(t, 1, resynced, must.Sprint("one completing registration"))
}

func TestResyncer_RefusesRepeatWithin10m(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name     string
		lineage  string
		ago      time.Duration
		confirms bool
	}{
		{name: "the same lineage a minute ago", lineage: "lineage-b", ago: time.Minute, confirms: false},
		{name: "the same lineage 11 minutes ago", lineage: "lineage-b", ago: 11 * time.Minute, confirms: true},
		{name: "another lineage a minute ago", lineage: "lineage-a", ago: time.Minute, confirms: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newResyncStub()
			c, runner := newResyncTestClient(t, stub, true)
			must.NoError(t, c.stateDB.PutLastResync(&cstructs.LastResync{
				Lineage: tc.lineage,
				At:      time.Now().Add(-tc.ago),
			}))

			reply := stub.markResync(c, "lineage-b", 77)
			sent := reply.Reported
			// A confirmation, when asked for, fails: the procedure cannot
			// run on this client.
			stub.mu.Lock()
			stub.mark = nil
			stub.mu.Unlock()
			c.resyncer.handle(reply, &sent)

			if tc.confirms {
				must.Len(t, 1, stub.getNodeRequests())
			} else {
				must.SliceEmpty(t, stub.getNodeRequests(), must.Sprint("refused before the confirmation"))
			}
			must.Eq(t, 0, runner.destroys.Load())
			pending, err := c.stateDB.GetResyncPending()
			must.NoError(t, err)
			must.Nil(t, pending)
		})
	}
}

func TestResyncer_ManualWhenAutoResyncOff(t *testing.T) {
	ci.Parallel(t)

	stub := newResyncStub()
	c, runner := newResyncTestClient(t, stub, false)

	reply := stub.markResync(c, "lineage-b", 77)
	sent := reply.Reported
	c.resyncer.handle(reply, &sent)

	must.SliceEmpty(t, stub.getNodeRequests())
	must.Eq(t, 0, runner.destroys.Load())
	pending, err := c.stateDB.GetResyncPending()
	must.NoError(t, err)
	must.Nil(t, pending)
	must.MapLen(t, 1, c.getAllocRunners())
}

func TestResyncer_BlockedRunnerHoldsAndRetries(t *testing.T) {
	ci.Parallel(t)

	stub := newResyncStub()
	runners := &resyncFakeRunners{gate: make(chan struct{})}
	c := newResyncClient(t, stub, runners.factory)
	alloc := resyncTestAlloc(c.NodeID(), false)
	stub.setAllocs(alloc)
	waitAllocsRunning(t, c, alloc.ID)

	r := c.resyncer
	r.destroyTimeout = func(interfaces.AllocRunner) time.Duration { return 50 * time.Millisecond }
	r.blockedRetry = 50 * time.Millisecond
	r.afterStop = func() { stub.setAllocs() }
	reply := stub.markResync(c, "lineage-b", 77)
	sent := reply.Reported
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.handle(reply, &sent)
	}()

	// The node event tells the operator which task does not stop.
	want := fmt.Sprintf("resync blocked: allocation %s, task %s does not stop", alloc.ID, "web")
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			for _, event := range stub.nodeEvents() {
				if event.Message == want && event.Subsystem == structs.NodeEventSubsystemCluster {
					return nil
				}
			}
			return fmt.Errorf("no node event %q", want)
		}),
		wait.Timeout(30*time.Second),
		wait.Gap(100*time.Millisecond),
	))
	runner := runners.get(alloc.ID)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return runner.destroys.Load() >= 3 }),
		wait.Timeout(10*time.Second),
		wait.Gap(20*time.Millisecond),
	), must.Sprint("the destroy is retried"))

	// The resync holds: its intent and the allocation's state are kept.
	select {
	case <-done:
		t.Fatal("the resync finished while a runner does not stop")
	default:
	}
	pending, err := c.stateDB.GetResyncPending()
	must.NoError(t, err)
	must.NotNil(t, pending)
	allocs, _, err := c.stateDB.GetAllAllocations()
	must.NoError(t, err)
	must.Len(t, 1, allocs)

	// A reply while it runs is ignored, also one of another mark.
	other := *reply
	other.MarkIndex = 78
	r.handle(&other, &sent)
	must.Len(t, 1, stub.getNodeRequests())

	close(runners.gate)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the resync did not finish once the runner stopped")
	}
	pending, err = c.stateDB.GetResyncPending()
	must.NoError(t, err)
	must.Nil(t, pending)
	allocs, _, err = c.stateDB.GetAllAllocations()
	must.NoError(t, err)
	must.SliceEmpty(t, allocs)
}

func TestResyncer_WaitsForCollectedRunners(t *testing.T) {
	ci.Parallel(t)

	stub := newResyncStub()
	c := newResyncClient(t, stub, nil)

	// A terminal allocation the servers no longer know: only the garbage
	// collector holds its runner, and its destroy takes a while.
	gate := make(chan struct{})
	alloc := resyncTestAlloc(c.NodeID(), false)
	runner := newResyncFakeRunner(&config.AllocRunnerConfig{Alloc: alloc}, gate)
	c.garbageCollector.MarkForCollection(alloc.ID, runner)

	r := c.resyncer
	reply := stub.markResync(c, "lineage-b", 77)
	sent := reply.Reported
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.handle(reply, &sent)
	}()

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return runner.destroys.Load() > 0 }),
		wait.Timeout(10*time.Second),
		wait.Gap(20*time.Millisecond),
	))
	select {
	case <-done:
		t.Fatal("the resync did not wait for the collected runner")
	case <-time.After(300 * time.Millisecond):
	}

	close(gate)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the resync did not finish once the collected runner was destroyed")
	}
	must.Eq(t, 0, c.garbageCollector.allocRunners.Length())
}

func TestResyncer_WaitsForRestore(t *testing.T) {
	ci.Parallel(t)

	// The state of a client restarted after a restore-bootstrap: two
	// allocations, which the servers list unchanged (lost, in truth) until
	// the resync completes. The leader answers the first registration from
	// the open mark.
	stub := newResyncStub()
	allocs := []*structs.Allocation{resyncTestAlloc("", false), resyncTestAlloc("", false)}
	stub.setAllocs(allocs...)
	db := state.NewMemDB(testlog.HCLogger(t))
	stub.mu.Lock()
	for _, alloc := range stub.allocs {
		must.NoError(t, db.PutAllocation(alloc.Copy()))
		must.NoError(t, db.PutTaskRunnerLocalState(alloc.ID, "web", &trstate.LocalState{}))
	}
	stub.mark = &structs.NodeResync{Lineage: "lineage-b", RequestedIndex: 77, Reason: structs.NodeResyncReasonLineage}
	stub.answerMark = true
	stub.mu.Unlock()

	// The restore is slow: it waits until the reply has been offered for a
	// while.
	runners := &resyncFakeRunners{restoreGate: make(chan struct{})}
	var readsBeforeRestore atomic.Int32
	readsBeforeRestore.Store(-1)
	go func() {
		deadline := time.Now().Add(30 * time.Second)
		for (stub.registerCount() == 0 || runners.restoring.Load() == 0) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		readsBeforeRestore.Store(int32(len(stub.getNodeRequests())))
		close(runners.restoreGate)
	}()

	c := newResyncClient(t, stub, runners.factory, func(conf *config.Config) {
		conf.StateDBFactory = func(hclog.Logger, string) (state.StateDB, error) { return db, nil }
	})

	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			last, err := c.stateDB.GetLastResync()
			if err != nil {
				return err
			}
			if last == nil {
				return errors.New("no resync completed")
			}
			return nil
		}),
		wait.Timeout(30*time.Second),
		wait.Gap(50*time.Millisecond),
	))
	must.Eq(t, 0, readsBeforeRestore.Load(), must.Sprint("the resync started before the restore finished"))
	for _, alloc := range allocs {
		ar := runners.get(alloc.ID)
		must.NotNil(t, ar, must.Sprintf("allocation %s was not restored", alloc.ID))
		must.True(t, ar.IsDestroyed(), must.Sprintf("restored runner %s not destroyed", alloc.ID))
	}
	must.MapEmpty(t, c.getAllocRunners())
	stored, _, err := c.stateDB.GetAllAllocations()
	must.NoError(t, err)
	must.SliceEmpty(t, stored)
	pending, err := c.stateDB.GetResyncPending()
	must.NoError(t, err)
	must.Nil(t, pending)
}

// resumeMark is the mark of the resyncs the resume tests leave unfinished.
const resumeMark = 77

// resumePending is the intent of a resync of resumeMark into lineage-b.
func resumePending() *cstructs.ResyncPending {
	return &cstructs.ResyncPending{Lineage: "lineage-b", MarkIndex: resumeMark, StartedAt: time.Now()}
}

// openResumeMark opens the stub's mark of resumeMark into lineage-b and makes
// the stub answer as the leader does while it is open. Every allocation
// update from now on is a late one.
func openResumeMark(stub *resyncStub) {
	stub.mu.Lock()
	stub.mark = &structs.NodeResync{Lineage: "lineage-b", RequestedIndex: resumeMark, Reason: structs.NodeResyncReasonLineage}
	stub.answerMark = true
	stub.mu.Unlock()
	stub.stopped.Store(true)
}

// restartAfterResyncCrash leaves c as a crash after step 3 of a resync does:
// the intent is in its state DB and it stops, its tasks going on. Only then
// the stub's mark is opened, which c would act on by itself. It returns a new
// client started over c's state with factory (nil: the real alloc runners).
func restartAfterResyncCrash(t *testing.T, stub *resyncStub, c *Client, factory config.AllocRunnerFactory) *Client {
	t.Helper()
	must.NoError(t, c.stateDB.PutResyncPending(resumePending()))
	must.NoError(t, c.Shutdown())
	openResumeMark(stub)

	conf := c.GetConfig().Copy()
	logger := testlog.HCLogger(t)
	conf.Logger = logger
	// Plugin instances that were not shut down.
	conf.PluginLoader = catalog.TestPluginLoaderWithOptions(t, "", conf.Options, nil)
	conf.PluginSingletonLoader = singleton.NewSingletonLoader(logger, conf.PluginLoader)
	conf.AllocRunnerFactory = factory
	restarted, err := NewClient(conf, consul.NewMockCatalog(logger), nil, regMock.NewServiceRegistrationHandler(logger), nil)
	must.NoError(t, err)
	t.Cleanup(func() { must.NoError(t, restarted.Shutdown()) })
	return restarted
}

// closingAPIListenerRegistrar closes the task API listeners at once. A client
// stopped as by a crash lives on in the test process with the listeners its
// runners opened in the tasks' secrets dirs, which would keep those tmpfs
// mounts busy; a crash closes them.
type closingAPIListenerRegistrar struct{}

func (closingAPIListenerRegistrar) Serve(_ context.Context, ln net.Listener) error {
	return ln.Close()
}

// waitResyncIntentCleared waits until the client's resync intent is cleared.
func waitResyncIntentCleared(t *testing.T, c *Client) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			pending, err := c.stateDB.GetResyncPending()
			if err != nil {
				return err
			}
			if pending != nil {
				return errors.New("the resync intent is still stored")
			}
			return nil
		}),
		wait.Timeout(60*time.Second),
		wait.Gap(50*time.Millisecond),
	))
}

// checkResumeComplete checks a client that resumed the resync of resumeMark
// at its start and finished it, without following the servers before.
func checkResumeComplete(t *testing.T, stub *resyncStub, c *Client) {
	t.Helper()

	must.SliceEmpty(t, stub.getNodeRequests(), must.Sprint("the resumed resync asks for no confirmation"))
	must.Eq(t, 0, stub.watchedWithMark.Load(), must.Sprint("the watcher queried the servers before the resync completed"))

	allocs, allocErrs, err := c.stateDB.GetAllAllocations()
	must.NoError(t, err)
	must.SliceEmpty(t, allocs)
	must.MapEmpty(t, allocErrs)
	must.MapEmpty(t, c.getAllocRunners())

	lineage, err := c.stateDB.GetClusterLineage()
	must.NoError(t, err)
	must.Eq(t, "lineage-b", lineage)
	last, err := c.stateDB.GetLastResync()
	must.NoError(t, err)
	must.NotNil(t, last)
	must.Eq(t, "lineage-b", last.Lineage)
	origins := stub.registeredOrigins()
	must.SliceNotEmpty(t, origins)
	must.Eq(t, structs.StateOrigin{Lineage: "lineage-b", Index: 0, AutoResync: true}, origins[len(origins)-1],
		must.Sprint("the client registers with the new lineage from index 0"))

	// The resyncer is done, and a later reply with the mark is a repeat.
	r := c.resyncer
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return !r.running
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(20*time.Millisecond),
	))
	r.mu.Lock()
	markIndex := r.markIndex
	r.mu.Unlock()
	must.Eq(t, uint64(resumeMark), markIndex)

	// The watcher runs again.
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return c.allocIndex.Load() > 0 }),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))

	// An update queued since the crash would be sent within a few sync
	// intervals.
	time.Sleep(5 * allocSyncIntv)
	must.Eq(t, 0, stub.lateUpdates.Load(), must.Sprint("an allocation update was sent"))
}

func TestResyncer_ResumeAfterCrashStep3(t *testing.T) {
	ci.Parallel(t)

	stub := newResyncStub()
	c1 := newResyncClient(t, stub, nil, func(conf *config.Config) {
		conf.APIListenerRegistrar = closingAPIListenerRegistrar{}
	})
	allocs := []*structs.Allocation{resyncTestAlloc(c1.NodeID(), false), resyncTestAlloc(c1.NodeID(), false)}
	stub.setAllocs(allocs...)
	waitAllocsRunning(t, c1, allocs[0].ID, allocs[1].ID)

	allocDir := c1.GetConfig().AllocDir
	must.NoError(t, os.MkdirAll(filepath.Join(allocDir, "leftover", "local"), 0o755))

	// The restored runners are real ones: their tasks run on.
	order := &destroyOrder{}
	c2 := restartAfterResyncCrash(t, stub, c1, order.factory)
	waitResyncIntentCleared(t, c2)

	for _, alloc := range allocs {
		order.mu.Lock()
		ar := order.runners[alloc.ID]
		order.mu.Unlock()
		must.NotNil(t, ar, must.Sprintf("allocation %s was not restored", alloc.ID))
		select {
		case <-ar.DestroyCh():
		default:
			t.Fatalf("the restored runner of allocation %s was not destroyed", alloc.ID)
		}
	}
	checkResumeComplete(t, stub, c2)

	entries, err := os.ReadDir(allocDir)
	must.NoError(t, err)
	must.SliceEmpty(t, entries, must.Sprint("the alloc dir is emptied"))
}

func TestResyncer_ResumeAfterCrashStep6(t *testing.T) {
	ci.Parallel(t)

	// The crash came after step 6: the allocations are removed.
	stub := newResyncStub()
	c1 := newResyncClient(t, stub, nil)
	nodeID, secretID := c1.NodeID(), c1.secretNodeID()

	c2 := restartAfterResyncCrash(t, stub, c1, nil)
	waitResyncIntentCleared(t, c2)
	checkResumeComplete(t, stub, c2)

	must.Eq(t, nodeID, c2.NodeID())
	must.Eq(t, secretID, c2.secretNodeID())
	stub.mu.Lock()
	registered := stub.node.ID
	stub.mu.Unlock()
	must.Eq(t, nodeID, registered)
}

func TestResyncer_ResumeOwnsProcedure(t *testing.T) {
	ci.Parallel(t)

	// The state of a client that crashed after step 3, with two
	// allocations. The leader answers its first registration from the open
	// mark: a reply with the mark the resumed procedure runs for.
	stub := newResyncStub()
	allocs := []*structs.Allocation{resyncTestAlloc("", false), resyncTestAlloc("", false)}
	stub.setAllocs(allocs...)
	db := state.NewMemDB(testlog.HCLogger(t))
	stub.mu.Lock()
	for _, alloc := range stub.allocs {
		must.NoError(t, db.PutAllocation(alloc.Copy()))
		must.NoError(t, db.PutTaskRunnerLocalState(alloc.ID, "web", &trstate.LocalState{}))
	}
	stub.mu.Unlock()
	must.NoError(t, db.PutResyncPending(resumePending()))
	openResumeMark(stub)

	// The destroys wait until the reply was handled.
	runners := &resyncFakeRunners{gate: make(chan struct{})}
	c := newResyncClient(t, stub, runners.factory, func(conf *config.Config) {
		conf.StateDBFactory = func(hclog.Logger, string) (state.StateDB, error) { return db, nil }
	})

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return stub.markReplies.Load() > 0 }),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))
	// The registration holds originLock until its response was handled: the
	// reply was offered to the resyncer.
	func() {
		c.originLock.Lock()
		defer c.originLock.Unlock()
	}()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return len(c.resyncReplies) == 0 }),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	), must.Sprint("the resyncer took the reply"))

	r := c.resyncer
	r.mu.Lock()
	running := r.running
	r.mu.Unlock()
	must.True(t, running, must.Sprint("the resumed procedure runs"))

	close(runners.gate)
	waitResyncIntentCleared(t, c)
	checkResumeComplete(t, stub, c)

	for _, alloc := range allocs {
		ar := runners.get(alloc.ID)
		must.NotNil(t, ar, must.Sprintf("allocation %s was not restored", alloc.ID))
		must.Eq(t, 1, ar.destroys.Load())
	}
	resynced := 0
	for _, origin := range stub.registeredOrigins() {
		if origin.Lineage == "lineage-b" {
			resynced++
		}
	}
	must.Eq(t, 1, resynced, must.Sprint("one completing registration"))

	sent := *c.stateOrigin()
	r.handle(&structs.NodeResyncReply{NodeID: c.NodeID(), Reported: sent, Lineage: "lineage-b", MarkIndex: resumeMark}, &sent)
	must.SliceEmpty(t, stub.getNodeRequests(), must.Sprint("a later reply with the mark is a repeat"))
}

func TestResyncer_DestroyTimeout(t *testing.T) {
	ci.Parallel(t)

	type task struct{ kill, delay time.Duration }
	cases := []struct {
		name       string
		tasks      []task
		groupDelay time.Duration
		maxKill    time.Duration
		noJob      bool
		want       time.Duration
	}{
		{
			name:    "the longest kill timeout",
			tasks:   []task{{kill: 5 * time.Second}, {kill: 20 * time.Second}},
			maxKill: 30 * time.Second,
			want:    20*time.Second + resyncDestroyGrace,
		},
		{
			name:    "capped by max_kill_timeout",
			tasks:   []task{{kill: 2 * time.Minute}},
			maxKill: 30 * time.Second,
			want:    30*time.Second + resyncDestroyGrace,
		},
		{
			name:  "no max_kill_timeout",
			tasks: []task{{kill: 2 * time.Minute}},
			want:  2*time.Minute + resyncDestroyGrace,
		},
		{
			name:    "a task's shutdown delay",
			tasks:   []task{{kill: 5 * time.Second, delay: 40 * time.Second}, {kill: 20 * time.Second}},
			maxKill: 30 * time.Second,
			want:    45*time.Second + resyncDestroyGrace,
		},
		{
			name:       "the group's shutdown delay",
			tasks:      []task{{kill: 5 * time.Second, delay: 10 * time.Second}},
			groupDelay: time.Minute,
			maxKill:    30 * time.Second,
			want:       time.Minute + 15*time.Second + resyncDestroyGrace,
		},
		{
			name:  "no job",
			noJob: true,
			want:  resyncDestroyGrace,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newOriginTestClient(t)
			c.config.MaxKillTimeout = tc.maxKill
			r := newResyncer(c)

			alloc := mock.Alloc()
			if tc.noJob {
				alloc.Job = nil
			} else {
				tg := alloc.Job.TaskGroups[0]
				template := tg.Tasks[0]
				tg.Tasks = nil
				for i, spec := range tc.tasks {
					task := template.Copy()
					task.Name = fmt.Sprintf("task-%d", i)
					task.KillTimeout = spec.kill
					task.ShutdownDelay = spec.delay
					tg.Tasks = append(tg.Tasks, task)
				}
				if tc.groupDelay > 0 {
					tg.ShutdownDelay = pointer.Of(tc.groupDelay)
				}
			}
			must.Eq(t, tc.want, r.destroyTimeoutOf(&emptyAllocRunner{alloc: alloc}))
		})
	}
}

func TestAllocProvidesCSIPlugin(t *testing.T) {
	ci.Parallel(t)

	noJob := mock.Alloc()
	noJob.Job = nil
	otherGroup := resyncTestAlloc("node", true)
	otherGroup.TaskGroup = "other"

	cases := []struct {
		name  string
		alloc *structs.Allocation
		want  bool
	}{
		{name: "a plugin task", alloc: resyncTestAlloc("node", true), want: true},
		{name: "no plugin task", alloc: resyncTestAlloc("node", false), want: false},
		{name: "no job", alloc: noJob, want: false},
		{name: "an unknown group", alloc: otherGroup, want: false},
		{name: "nil", alloc: nil, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, allocProvidesCSIPlugin(tc.alloc))
		})
	}
}
