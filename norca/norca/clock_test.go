// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/hashicorp/raft"
	autopilot "github.com/hashicorp/raft-autopilot"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

func TestClockState_Observe(t *testing.T) {
	ci.Parallel(t)

	type sample struct{ ahead, roundTrip time.Duration }
	const ms = time.Millisecond
	twice := func(ahead, roundTrip time.Duration) []sample {
		return []sample{{ahead, roundTrip}, {ahead, roundTrip}}
	}
	cases := []struct {
		name    string
		samples []sample
		want    clockVerdict
	}{
		{"none", nil, clockUnknown},
		{"one is not enough", []sample{{5 * time.Second, ms}}, clockUnknown},
		{"ahead", twice(1100*ms, 10*ms), clockAhead},
		{"behind", twice(-1100*ms, 10*ms), clockBehind},
		{"agrees", twice(300*ms, 10*ms), clockAgrees},
		{"between the limits", twice(800*ms, 10*ms), clockUnknown},
		{"slow answers explain it", twice(5*time.Second, 9*time.Second), clockUnknown},
		{"slow answers do not explain it", twice(5*time.Second, 7*time.Second), clockAhead},
		{"slow answers do not show that it agrees", twice(0, 1100*ms), clockUnknown},
		{"another direction each time", []sample{{5 * time.Second, ms}, {-5 * time.Second, ms}, {5 * time.Second, ms}}, clockUnknown},
		{"a jump back and forth", append(twice(0, ms), sample{5 * time.Second, ms}, sample{0, ms}, sample{5 * time.Second, ms}), clockAgrees},
		{"differs until it is well below the limit", append(twice(5*time.Second, ms), twice(800*ms, ms)...), clockAhead},
		{"differs during slow answers", append(twice(5*time.Second, ms), twice(0, time.Minute)...), clockAhead},
		{"agrees again", append(twice(5*time.Second, ms), twice(400*ms, ms)...), clockAgrees},
		{"from ahead to behind", append(twice(5*time.Second, ms), twice(-5*time.Second, ms)...), clockBehind},
		{"largest", twice(math.MaxInt64, 0), clockAhead},
		{"smallest", twice(math.MinInt64, 0), clockBehind},
		{"largest round trip", twice(math.MinInt64, math.MaxInt64), clockUnknown},
		{"negative round trip", twice(5*time.Second, -ms), clockUnknown},
		{"smallest round trip", twice(math.MaxInt64, math.MinInt64), clockUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var c clockState
			for _, s := range tc.samples {
				c.observe(s.ahead, s.roundTrip)
			}
			must.Eq(t, tc.want, c.verdict)
			must.LessEq(t, maxClockDifference, c.difference.Abs())
		})
	}
}

// A single value that is far off is not shown as the difference either.
func TestClockState_Difference(t *testing.T) {
	ci.Parallel(t)

	var c clockState
	c.observe(20*time.Millisecond, time.Millisecond)
	c.observe(30*time.Millisecond, time.Millisecond)
	must.Eq(t, 30*time.Millisecond, c.difference)
	c.observe(time.Hour, time.Millisecond)
	must.Eq(t, 30*time.Millisecond, c.difference)
	c.observe(time.Hour, time.Millisecond)
	must.Eq(t, time.Hour, c.difference)
}

// clockHarness is a leader whose clients say what their clocks do.
type clockHarness struct {
	*testing.T
	srv     *Server
	watcher *clockWatcher
	now     time.Time
	logs    *syncBuffer

	ids   []string                 // of the nodes
	ahead map[string]time.Duration // their clocks
}

func newClockHarness(t *testing.T) *clockHarness {
	logs := &syncBuffer{}
	srv, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.Logger.RegisterSink(hclog.NewSinkAdapter(&hclog.LoggerOptions{Output: logs}))
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, srv.RPC)
	return &clockHarness{T: t, srv: srv, watcher: &clockWatcher{srv: srv}, now: time.Now(), logs: logs,
		ahead: map[string]time.Duration{}}
}

// nodes adds nodes that are registered.
func (h *clockHarness) nodes(n int) []string {
	h.Helper()
	ids := make([]string, n)
	for i := range ids {
		node := mock.Node()
		ids[i] = node.ID
		_, _, err := h.srv.raftApply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
		must.NoError(h, err)
		_, err = h.srv.resetHeartbeatTimer(node.ID)
		must.NoError(h, err)
	}
	h.ids = append(h.ids, ids...)
	return ids
}

// beat sends three heartbeats of each node, so that after the first one of the last node all have
// sent two.
func (h *clockHarness) beat() {
	h.Helper()
	for range 3 {
		for _, id := range h.ids {
			h.heartbeat(id)
		}
	}
}

func (h *clockHarness) heartbeat(id string) structs.NodeUpdateResponse {
	h.Helper()
	var resp structs.NodeUpdateResponse
	must.NoError(h, h.srv.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{
		NodeID: id, Status: structs.NodeStatusReady,
		Clock:        &structs.ClockSample{Server: h.srv.config.NodeID, Ahead: h.ahead[id], RoundTrip: time.Millisecond},
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &resp))
	return resp
}

// set sets the clocks of nodes.
func (h *clockHarness) set(ahead time.Duration, ids ...string) {
	for _, id := range ids {
		h.ahead[id] = ahead
	}
}

// look sends the heartbeats and lets the leader look at them.
func (h *clockHarness) look() {
	h.Helper()
	h.beat()
	h.pass()
}

func (h *clockHarness) pass() {
	h.Helper()
	must.NoError(h, h.watcher.pass(h.now))
}

func (h *clockHarness) node(id string) *structs.Node {
	h.Helper()
	node, err := h.srv.State().NodeByID(nil, id)
	must.NoError(h, err)
	must.NotNil(h, node)
	return node
}

// events returns the messages of the events about the clock of a node.
func (h *clockHarness) events(id string) []string {
	h.Helper()
	var messages []string
	for _, event := range h.node(id).Events {
		if event.Subsystem == structs.NodeEventSubsystemClock {
			messages = append(messages, event.Message)
		}
	}
	return messages
}

// newLeader forgets what the leader knew, as when another one takes over.
func (h *clockHarness) newLeader() {
	h.Helper()
	must.NoError(h, h.srv.clearAllHeartbeatTimers())
	must.NoError(h, h.srv.initializeHeartbeatTimers())
	h.watcher = &clockWatcher{srv: h.srv}
}

func TestNode_UpdateStatus_Clock(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	id := h.nodes(1)[0]
	h.beat() // from initializing to ready
	written := h.node(id).ModifyIndex

	h.set(5*time.Second, id)
	h.beat()
	begin := time.Now()
	resp := h.heartbeat(id)
	must.NotNil(t, resp.Clock)
	must.Eq(t, h.srv.config.NodeID, resp.Clock.Server)
	must.Between(t, begin.UnixNano(), resp.Clock.Time, time.Now().UnixNano())
	must.False(t, resp.Clock.Differs, must.Sprint("no event says so yet"))
	must.Zero(t, resp.Index, must.Sprint("the heartbeat wrote to Raft"))
	must.Eq(t, written, h.node(id).ModifyIndex)

	h.pass()
	written = h.node(id).ModifyIndex
	must.True(t, h.heartbeat(id).Clock.Differs)
	must.Eq(t, written, h.node(id).ModifyIndex)
}

// What a client found out about the clock of another server says nothing about this one, and one
// client cannot speak for another.
func TestNode_UpdateStatus_ClockOfOthers(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	id := h.nodes(1)[0]
	h.beat()
	for _, server := range []string{"", "another"} {
		for range 3 {
			var resp structs.NodeUpdateResponse
			must.NoError(t, h.srv.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{
				NodeID: id, Status: structs.NodeStatusReady,
				Clock:        &structs.ClockSample{Server: server, Ahead: time.Hour},
				WriteRequest: structs.WriteRequest{Region: "global"},
			}, &resp))
		}
	}
	h.pass()
	must.SliceEmpty(t, h.events(id))
}

func TestNode_UpdateStatus_ClockACL(t *testing.T) {
	ci.Parallel(t)

	srv, root, cleanup := TestACLServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	node := mock.Node()
	_, _, err := srv.raftApply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
	must.NoError(t, err)

	beat := func(token string) structs.NodeUpdateResponse {
		var resp structs.NodeUpdateResponse
		for range 2 {
			must.NoError(t, srv.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{
				NodeID: node.ID, Status: structs.NodeStatusReady,
				Clock:        &structs.ClockSample{Server: srv.config.NodeID, Ahead: time.Hour},
				WriteRequest: structs.WriteRequest{Region: "global", AuthToken: token},
			}, &resp))
		}
		return resp
	}
	must.Nil(t, beat(root.SecretID).Clock)
	must.SliceEmpty(t, srv.nodeHeartbeater.clocks().previous)
	must.NotNil(t, beat(node.SecretID).Clock)
	must.Len(t, 1, srv.nodeHeartbeater.clocks().previous)
}

func TestClockWatcher_Events(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	id := h.nodes(1)[0]
	h.beat()

	broker, err := h.srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics: map[structs.Topic][]string{structs.TopicNode: {id}},
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()
	next := func() *structs.NodeEvent {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for {
			events, err := sub.Next(ctx)
			must.NoError(t, err)
			for _, event := range events.Events {
				if event.Type == structs.TypeNodeEvent { // not its registration
					return event.Payload.(*structs.NodeStreamEvent).Node.LastClockEvent()
				}
			}
		}
	}

	// No end without a begin.
	h.look()
	must.SliceEmpty(t, h.events(id))

	begin, end := structs.NodeClockEventDiffers, structs.NodeClockEventAgrees
	h.set(3200*time.Millisecond, id)
	h.look()
	must.Eq(t, []string{begin}, h.events(id))
	event := next()
	must.Eq(t, begin, event.Message)
	must.Eq(t, map[string]string{"difference": "3.2s ahead", "leader": h.srv.config.NodeName}, event.Details)

	// It is told once, by a new leader too.
	h.pass()
	h.set(-4*time.Second, id)
	h.look()
	h.newLeader()
	h.pass()
	h.look()
	must.Eq(t, []string{begin}, h.events(id))

	// A new leader ends what the one before began.
	h.newLeader()
	h.set(-20*time.Millisecond, id)
	h.look()
	must.Eq(t, []string{begin, end}, h.events(id))
	event = next()
	must.Eq(t, end, event.Message)
	must.Eq(t, "20ms behind", event.Details["difference"])
	must.False(t, h.heartbeat(id).Clock.Differs)

	// A clock that comes and goes is not told each time.
	h.set(3*time.Second, id)
	h.look()
	must.Eq(t, []string{begin, end}, h.events(id))
	h.now = h.now.Add(clockEventPause + time.Minute)
	h.pass()
	must.Eq(t, []string{end, begin}, h.events(id))
	must.Eq(t, begin, next().Message)
}

// A new leader cannot tell from a difference between the limits that the clock agrees again.
func TestClockWatcher_NoEndWithoutKnowledge(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	id := h.nodes(1)[0]
	h.set(3*time.Second, id)
	h.look()
	h.newLeader()
	h.set(700*time.Millisecond, id)
	h.look()
	must.Eq(t, []string{structs.NodeClockEventDiffers}, h.events(id))
}

func TestClockWatcher_NodesThatAreGone(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	ids := h.nodes(7)
	h.set(time.Minute, ids[:3]...)
	h.beat()

	// Deleted without the end of its timer, as when that comes in this moment.
	_, _, err := h.srv.raftApply(structs.NodeBatchDeregisterRequestType, &structs.NodeBatchDeregisterRequest{NodeIDs: ids[:1]})
	must.NoError(t, err)
	h.srv.invalidateHeartbeat(ids[1])
	h.pass()

	must.SliceEmpty(t, h.events(ids[1]))
	must.Eq(t, []string{structs.NodeClockEventDiffers}, h.events(ids[2]))
}

// count returns how many nodes have events about their clock.
func (h *clockHarness) count() (n int) {
	h.Helper()
	for _, id := range h.ids {
		if len(h.events(id)) > 0 {
			n++
		}
	}
	return n
}

func TestClockWatcher_EventLimit(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	ids := h.nodes(3 * maxClockEvents)
	differing := maxClockEvents + 10
	h.set(time.Minute, ids[:differing]...)
	h.beat()

	h.pass()
	must.Eq(t, maxClockEvents, h.count())
	writes := map[uint64]bool{}
	for _, id := range ids {
		if event := h.node(id).LastClockEvent(); event != nil {
			writes[event.CreateIndex] = true
		}
	}
	must.MapLen(t, 1, writes, must.Sprint("more than one write"))

	h.pass()
	must.Eq(t, differing, h.count())
	h.pass()
	must.Eq(t, differing, h.count())

	got := h.srv.clockGauges()
	must.Eq(t, differing, got.nodesDiffering)
	must.Eq(t, time.Minute, got.nodeMax)
}

const (
	ownClockDiffers = "its own clock seems to be off"
	ownClockAgrees  = "the clocks of most nodes agree with that of this server again"
)

func (h *clockHarness) logged(line string) int { return strings.Count(h.logs.String(), line) }

// The clock of the leader is set to a wrong time, and back. The nodes find out one after the other.
func TestClockWatcher_OwnClockSet(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	ids := h.nodes(10)
	differing := ids[9]
	h.set(-time.Minute, differing)
	h.look()
	must.Eq(t, 1, h.count())

	step := func(by time.Duration) {
		for _, id := range h.ids {
			h.ahead[id] += by
		}
		for _, id := range h.ids {
			h.heartbeat(id)
			h.heartbeat(id)
			h.pass()
		}
	}
	step(time.Minute)
	must.Eq(t, 1, h.count())
	must.Len(t, 1, h.events(differing), must.Sprint("nothing ends by a clock that is off itself"))
	must.Eq(t, 1, h.logged(ownClockDiffers))
	must.Eq(t, 0, h.logged(ownClockAgrees))

	step(-time.Minute)
	must.Eq(t, 1, h.count())
	must.Eq(t, 1, h.logged(ownClockDiffers))
	must.Eq(t, 1, h.logged(ownClockAgrees))

	// A node that is off for itself is told again.
	h.set(5*time.Second, ids[0])
	h.look()
	must.Eq(t, 2, h.count())
}

// The clock of the leader drifts: the nodes reach the limit one by one.
func TestClockWatcher_OwnClockDrifts(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	for i, id := range h.nodes(10) {
		h.set(time.Duration(i)*10*time.Millisecond, id)
	}
	for range 40 {
		for _, id := range h.ids {
			h.ahead[id] += 30 * time.Millisecond
		}
		h.look()
	}
	must.Eq(t, 0, h.count())
	must.Eq(t, 1, h.logged(ownClockDiffers))
}

// Nodes that differ in both directions are not a sign that the leader is off.
func TestClockWatcher_BothDirections(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	ids := h.nodes(7)
	h.set(5*time.Second, ids[:3]...)
	h.set(-5*time.Second, ids[3:6]...)
	h.look()
	must.Eq(t, 6, h.count())
	must.Eq(t, 0, h.logged(ownClockDiffers))
}

// A few nodes cannot show that the clock of the leader is off, so each is told.
func TestClockWatcher_FewNodes(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	h.set(5*time.Second, h.nodes(minCrowd-1)...)
	h.look()
	must.Eq(t, minCrowd-1, h.count())
	must.Eq(t, 0, h.logged(ownClockDiffers))
}

// The first nodes that a new leader hears of do not show yet whose clock is off.
func TestClockWatcher_WaitsForMostNodes(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	ids := h.nodes(8)
	h.set(5*time.Second, ids[:3]...)
	for _, id := range ids[:4] {
		h.heartbeat(id)
		h.heartbeat(id)
		h.pass()
		must.Eq(t, 0, h.count())
	}
	h.look()
	must.Eq(t, 3, h.count())
}

// The time is that of the leader, also when another server passes the heartbeat on.
func TestNode_UpdateStatus_ClockForwarded(t *testing.T) {
	ci.Parallel(t)

	conf := func(c *Config) { c.BootstrapExpect = 3; c.NumSchedulers = 0 }
	s1, cleanup1 := TestServer(t, conf)
	defer cleanup1()
	s2, cleanup2 := TestServer(t, conf)
	defer cleanup2()
	s3, cleanup3 := TestServer(t, conf)
	defer cleanup3()
	TestJoin(t, s1, s2, s3)
	leader := waitForLeaderOf(t, s1, s2, s3)
	follower := s1
	if follower == leader {
		follower = s2
	}

	node := mock.Node()
	codec := rpcClient(t, follower)
	var registered structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.Register", &structs.NodeRegisterRequest{
		Node: node, WriteRequest: structs.WriteRequest{Region: "global"},
	}, &registered))
	var sample *structs.ClockSample
	for range 3 {
		var resp structs.NodeUpdateResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateStatus", &structs.NodeUpdateStatusRequest{
			NodeID: node.ID, Status: structs.NodeStatusReady, Clock: sample,
			WriteRequest: structs.WriteRequest{Region: "global"},
		}, &resp))
		must.NotNil(t, resp.Clock)
		must.Eq(t, leader.config.NodeID, resp.Clock.Server)
		sample = &structs.ClockSample{Server: resp.Clock.Server, Ahead: -time.Minute, RoundTrip: time.Millisecond}
	}
	clocks := leader.nodeHeartbeater.clocks()
	must.Eq(t, []time.Duration{-time.Minute}, clocks.differences)
	must.Eq(t, 1, clocks.differing)
	must.Eq(t, 0, follower.nodeHeartbeater.clocks().active)
}

// Only the leader writes the events about the clocks.
func TestNode_EmitEvents_Clock(t *testing.T) {
	ci.Parallel(t)

	h := newClockHarness(t)
	id := h.nodes(1)[0]
	var resp structs.EmitNodeEventsResponse
	err := h.srv.RPC("Node.EmitEvents", &structs.EmitNodeEventsRequest{
		NodeEvents: map[string][]*structs.NodeEvent{id: {
			structs.NewNodeEvent().SetSubsystem(structs.NodeEventSubsystemClock).SetMessage(structs.NodeClockEventDiffers),
		}},
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &resp)
	must.ErrorContains(t, err, "written by the servers only")
	must.SliceEmpty(t, h.events(id))
}

func TestStatsFetcher_Clock(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	f := NewStatsFetcher(hclog.New(&hclog.LoggerOptions{Output: logs}), nil, "global")
	server := &autopilot.Server{ID: "id-2", Name: "server-2"}
	sent := time.Now()
	observe := func(ahead time.Duration) {
		f.observeClock(server, sent, sent.Add(2*time.Millisecond), sent.Add(time.Millisecond+ahead))
	}
	state := func() clockState { return f.clocks()[server.ID] }

	observe(2 * time.Second)
	must.False(t, state().differs())
	must.Eq(t, "", logs.String())
	for range 3 {
		observe(2 * time.Second)
	}
	must.True(t, state().differs())
	must.Eq(t, 2*time.Second, state().difference)
	for range 3 {
		observe(-100 * time.Millisecond)
	}
	must.False(t, state().differs())
	must.Eq(t, -100*time.Millisecond, state().difference)
	must.Eq(t, 1, strings.Count(logs.String(), "[WARN]"))
	must.StrContains(t, logs.String(), "the clock of a server differs from that of this server: server=server-2 difference=\"2s ahead\"")
	must.Eq(t, 1, strings.Count(logs.String(), "the clock of a server agrees with that of this server again"))

	// A server that is not asked any more has no clock, and a later term of the leader begins anew.
	f.Fetch(context.Background(), nil)
	must.MapEmpty(t, f.clocks())
	observe(0)
	f.forgetClocks()
	must.MapEmpty(t, f.clocks())
}

// The servers tell their time, and the leader compares it with its own.
func TestStatsFetcher_ClockOfServers(t *testing.T) {
	ci.Parallel(t)

	conf := func(c *Config) {
		c.BootstrapExpect = 2
		c.NumSchedulers = 0
		c.ServerHealthInterval = 50 * time.Millisecond
	}
	s1, cleanup1 := TestServer(t, conf)
	defer cleanup1()
	s2, cleanup2 := TestServer(t, conf)
	defer cleanup2()
	TestJoin(t, s1, s2)
	leader := waitForLeaderOf(t, s1, s2)

	must.Wait(t, wait.InitialSuccess(wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond), wait.BoolFunc(func() bool {
		clocks := leader.statsFetcher.clocks()
		return clocks[raft.ServerID(s1.config.NodeID)].verdict == clockAgrees &&
			clocks[raft.ServerID(s2.config.NodeID)].verdict == clockAgrees
	})))
	must.Eq(t, 0, leader.clockGauges().serversDiffering)
}

func TestServer_GetClusterHealth_Clock(t *testing.T) {
	ci.Parallel(t)

	// The only look at the servers is that at the begin of the term.
	srv, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0; c.ServerHealthInterval = time.Hour })
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	health := func() structs.ServerHealth {
		t.Helper()
		var reply structs.OperatorHealthReply
		must.NoError(t, srv.RPC("Operator.ServerHealth", &structs.GenericRequest{
			QueryOptions: structs.QueryOptions{Region: "global"},
		}, &reply))
		must.Len(t, 1, reply.Servers)
		return reply.Servers[0]
	}
	healthy := health().Healthy

	sent := time.Now()
	for range 2 {
		srv.statsFetcher.observeClock(&autopilot.Server{ID: raft.ServerID(srv.config.NodeID)}, sent, sent, sent.Add(-time.Minute))
	}
	got := health()
	must.True(t, got.ClockDiffers)
	must.Eq(t, -time.Minute, got.ClockAhead)
	must.Eq(t, healthy, got.Healthy, must.Sprint("the clock does not count for the health"))
	gauges := srv.clockGauges()
	must.Eq(t, 1, gauges.serversDiffering)
	must.Eq(t, time.Minute, gauges.serverMax)
}
