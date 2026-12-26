// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"net/rpc"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// beatFleet is a leader with the real heartbeat code and clients that send a heartbeat when they
// were told to. It runs in the virtual time of synctest.
type beatFleet struct {
	t    *testing.T
	srv  *Server
	stop chan struct{}

	l     sync.Mutex
	index uint64
	lost  map[string]bool
	down  map[string]time.Time // when the leader marked the node
}

// noFSM is what the Raft of the test needs to have a leader.
type noFSM struct{ raft.FSM }

func (noFSM) Apply(*raft.Log) any { return nil }

func newBeatFleet(t *testing.T, clients int) *beatFleet {
	t.Helper()
	f := &beatFleet{t: t, stop: make(chan struct{}), lost: map[string]bool{}, down: map[string]time.Time{}}
	conf := DefaultConfig()
	f.srv = &Server{config: conf, logger: hclog.NewInterceptLogger(&hclog.LoggerOptions{Level: hclog.Off}), fsm: &nomadFSM{state: state.TestStateStore(t)}, rpcServer: rpc.NewServer()}
	f.srv.nodeHeartbeater = newNodeHeartbeater(f.srv)
	must.NoError(t, f.srv.rpcServer.RegisterName("Node", &beatEndpoint{f}))

	store, rc := raft.NewInmemStore(), raft.DefaultConfig()
	rc.LocalID, rc.Logger = "leader", f.srv.logger
	addr, trans := raft.NewInmemTransport("")
	snaps := raft.NewDiscardSnapshotStore()
	must.NoError(t, raft.BootstrapCluster(rc, store, store, snaps, trans,
		raft.Configuration{Servers: []raft.Server{{ID: rc.LocalID, Address: addr}}}))
	var err error
	f.srv.raft, err = raft.NewRaft(rc, noFSM{}, store, store, snaps, trans)
	must.NoError(t, err)
	t.Cleanup(f.close)
	time.Sleep(time.Minute)
	must.True(t, f.srv.IsLeader())

	for range clients {
		id := uuid.Generate()
		f.index++
		must.NoError(t, f.srv.State().UpsertNode(structs.MsgTypeTestSetup, f.index, &structs.Node{ID: id, SecretID: uuid.Generate(), Name: id,
			Datacenter: "dc1", NodePool: structs.NodePoolDefault, Status: structs.NodeStatusReady, StatusUpdatedAt: time.Now().Unix()}))
		go f.client(id)
	}
	must.Eq(t, clients, f.nodes())
	return f
}

func (f *beatFleet) client(id string) {
	for {
		f.l.Lock()
		isLost := f.lost[id]
		f.l.Unlock()
		if isLost {
			return
		}
		ttl, err := f.srv.resetHeartbeatTimer(id)
		if err != nil {
			f.t.Error(err)
			return
		}
		select {
		case <-time.After(ttl):
		case <-f.stop:
			return
		}
	}
}

// nodes counts the nodes in the state.
func (f *beatFleet) nodes() (n int) {
	iter, err := f.srv.State().Nodes(nil)
	must.NoError(f.t, err)
	for iter.Next() != nil {
		n++
	}
	return n
}

// newLeader gives the leadership to a server that knows only the state.
func (f *beatFleet) newLeader() {
	f.t.Helper()
	must.NoError(f.t, f.srv.clearAllHeartbeatTimers())
	must.NoError(f.t, f.srv.initializeHeartbeatTimers())
}

// lose lets every nth client go.
func (f *beatFleet) lose(nth int) int {
	f.t.Helper()
	iter, err := f.srv.State().Nodes(nil)
	must.NoError(f.t, err)
	f.l.Lock()
	defer f.l.Unlock()
	i := 0
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		if i++; i%nth == 0 {
			f.lost[raw.(*structs.Node).ID] = true
		}
	}
	return len(f.lost)
}

// marked returns how many sound and how many lost nodes were marked as down, and when the last
// lost one was.
func (f *beatFleet) marked() (sound, lost int, last time.Time) {
	f.l.Lock()
	defer f.l.Unlock()
	for id, at := range f.down {
		if !f.lost[id] {
			sound++
			continue
		}
		if lost++; at.After(last) {
			last = at
		}
	}
	return sound, lost, last
}

func (f *beatFleet) close() {
	close(f.stop)
	must.NoError(f.t, f.srv.clearAllHeartbeatTimers())
	must.NoError(f.t, f.srv.raft.Shutdown().Error())
	synctest.Wait()
}

type beatEndpoint struct{ f *beatFleet }

// UpdateStatus is called by the leader when a node did not send its heartbeat.
func (e *beatEndpoint) UpdateStatus(args *structs.NodeUpdateStatusRequest, _ *structs.NodeUpdateResponse) error {
	e.f.l.Lock()
	defer e.f.l.Unlock()
	e.f.down[args.NodeID] = time.Now()
	e.f.index++
	return e.f.srv.State().UpdateNodeStatus(structs.MsgTypeTestSetup, e.f.index, args.NodeID, args.Status, time.Now().Unix(), nil)
}

// The new leader does not know when the clients were told to send their next heartbeat. It takes
// no sound node for down, however many clients there are, and finds a lost one as soon as a sound
// one would have reported.
func TestHeartbeat_NewLeader(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		clients int
		found   time.Duration // after the change of the leader
	}{
		{100, 5 * time.Minute}, {1000, 5 * time.Minute}, {5000, 5 * time.Minute}, {7000, 5 * time.Minute},
		{8000, 330 * time.Second}, {10000, 410 * time.Second},
	} {
		t.Run(fmt.Sprintf("%d clients", tc.clients), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newBeatFleet(t, tc.clients)
				time.Sleep(20 * time.Minute)
				for range 4 {
					f.newLeader()
					time.Sleep(5 * time.Minute)
				}
				sound, _, _ := f.marked()
				t.Logf("%d sound nodes marked with a new leader each 5 minutes", sound)
				must.Zero(t, sound)

				time.Sleep(20 * time.Minute)
				lost := f.lose(10) // together with the leader
				at := time.Now()
				f.newLeader()
				time.Sleep(20 * time.Minute)
				sound, found, last := f.marked()
				t.Logf("%d of %d lost nodes found, the last one after %s; %d sound ones marked", found, lost, last.Sub(at), sound)
				must.Zero(t, sound)
				must.Eq(t, lost, found)
				must.Eq(t, tc.found, last.Sub(at))
			})
		})
	}
}

// Half of a large region is lost together with the leader. The next leader marks all of them at the
// same moment, and is lost too. The sound nodes were told to wait as for the whole region, which
// the third leader has to know. Later on the nodes that are down count no more.
func TestHeartbeat_NewLeaderAfterManyWentDown(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		f := newBeatFleet(t, 10_000)
		time.Sleep(20 * time.Minute)
		must.Eq(t, 5000, f.lose(2))
		f.newLeader()
		time.Sleep(410*time.Second + time.Millisecond)
		sound, found, _ := f.marked()
		must.Zero(t, sound)
		must.Eq(t, 5000, found)

		f.newLeader()
		time.Sleep(20 * time.Minute)
		sound, _, _ = f.marked()
		must.Zero(t, sound)

		lost := f.lose(3)
		at := time.Now()
		f.newLeader()
		time.Sleep(20 * time.Minute)
		sound, found, last := f.marked()
		must.Zero(t, sound)
		must.Eq(t, lost, found)
		must.Eq(t, 5*time.Minute, last.Sub(at))
	})
}

// The time that a new leader waits, with the default settings and with others.
func TestHeartbeat_FailoverTTL(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	ago := func(n int, since time.Duration) []time.Time { return slices.Repeat([]time.Time{now.Add(-since)}, n) }
	for name, tc := range map[string]struct {
		set      func(*Config)
		nodes    int
		wentDown []time.Time
		want     time.Duration
	}{
		"no node":                       {want: 300 * time.Second},
		"as many as the setting allows": {nodes: 7250, want: 300 * time.Second},
		"more":                          {nodes: 7251, want: 300*time.Second + 40*time.Millisecond},
		"a large region":                {nodes: 10_000, want: 410 * time.Second},
		"half went down now":            {nodes: 5000, wentDown: ago(5000, 0), want: 410 * time.Second},
		"half went down a minute ago":   {nodes: 5000, wentDown: ago(5000, time.Minute), want: 350 * time.Second},
		"half went down long ago":       {nodes: 5000, wentDown: ago(5000, time.Hour), want: 300 * time.Second},
		"some now, many long ago": {nodes: 9000, wentDown: append(ago(5000, time.Hour), ago(1000, 0)...),
			want: 410 * time.Second},
		"a clock ahead": {nodes: 5000, wentDown: ago(5000, -time.Hour), want: 410 * time.Second},
		"a longer setting": {set: func(c *Config) { c.FailoverHeartbeatTTL = time.Hour }, nodes: 10_000,
			want: time.Hour},
		"a setting shorter than the heartbeats": {set: func(c *Config) { c.FailoverHeartbeatTTL = time.Second }, nodes: 100,
			want: 30 * time.Second},
		"a long shortest interval": {set: func(c *Config) { c.MinHeartbeatTTL = 200 * time.Second }, nodes: 1,
			want: 410 * time.Second},
		"a higher rate": {set: func(c *Config) { c.MaxHeartbeatsPerSecond = 100 }, nodes: 10_000,
			want: 300 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			conf := DefaultConfig()
			if tc.set != nil {
				tc.set(conf)
			}
			h := &nodeHeartbeater{srv: &Server{config: conf}}
			got, _ := h.failoverTTL(tc.nodes, tc.wentDown)
			must.Between(t, tc.want-10*time.Second, got, tc.want) // the time of the test itself
			if len(tc.wentDown) == 0 {
				must.Eq(t, tc.want, got)
			}
		})
	}
}
