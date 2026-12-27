// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

func TestOwnClock(t *testing.T) {
	ci.Parallel(t)

	var logs bytes.Buffer
	clock := &ownClock{logger: hclog.New(&hclog.LoggerOptions{Output: &logs})}
	must.Nil(t, clock.takeSample())

	sent := time.Now()
	answer := func(ahead time.Duration, differs bool) {
		clock.answered(sent, sent.Add(20*time.Millisecond), &structs.ServerClock{
			Server: "leader", Time: sent.Add(10*time.Millisecond - ahead).UnixNano(), Differs: differs,
		})
	}
	answer(3*time.Second, false)
	must.Eq(t, &structs.ClockSample{Server: "leader", Ahead: 3 * time.Second, RoundTrip: 20 * time.Millisecond}, clock.takeSample())
	must.Nil(t, clock.takeSample(), must.Sprint("a sample is reported once: later it is an old one"))
	must.Eq(t, "", logs.String())

	// Without the time of a leader there is nothing to compare with.
	clock.answered(sent, sent, nil)
	must.Nil(t, clock.takeSample())

	for range 3 {
		answer(3*time.Second, true)
	}
	must.Eq(t, 1, strings.Count(logs.String(), "[WARN]"))
	must.StrContains(t, logs.String(), `difference="3s ahead"`)
	for range 3 {
		answer(0, false)
	}
	must.Eq(t, 1, strings.Count(logs.String(), "[WARN]"))
	must.Eq(t, 1, strings.Count(logs.String(), "agrees with that of the leader again"))
}

// otherClockHandler passes the RPCs of a client on to a server whose clock is behind that of the client.
type otherClockHandler struct {
	server config.RPCHandler
	behind atomic.Int64
	down   atomic.Bool
}

func (h *otherClockHandler) RPC(method string, args, reply any) error {
	if h.down.Load() {
		return errors.New("no servers")
	}
	err := h.server.RPC(method, args, reply)
	if resp, ok := reply.(*structs.NodeUpdateResponse); ok && resp.Clock != nil {
		resp.Clock.Time -= h.behind.Load()
	}
	return err
}

// The difference of the clock of a client gets to the events of its node and to its own log, and
// so does the end of it.
func TestClient_ClockDifference(t *testing.T) {
	ci.Parallel(t)

	srv, _, cleanupSrv := testServer(t, func(c *norca.Config) { c.MinHeartbeatTTL = 100 * time.Millisecond })
	defer cleanupSrv()
	testutil.WaitForLeader(t, srv.RPC)

	handler := &otherClockHandler{server: srv}
	handler.behind.Store(int64(time.Minute))
	logs := &syncBuffer{}
	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = handler
		c.Logger.(hclog.InterceptLogger).RegisterSink(hclog.NewSinkAdapter(&hclog.LoggerOptions{Output: logs}))
	})
	defer cleanup()

	waitFor := func(message, level, line string) *structs.NodeEvent {
		t.Helper()
		var event *structs.NodeEvent
		must.Wait(t, wait.InitialSuccess(wait.Timeout(60*time.Second), wait.Gap(50*time.Millisecond), wait.BoolFunc(func() bool {
			node, err := srv.State().NodeByID(nil, c1.NodeID())
			if err != nil || node == nil {
				return false
			}
			event = node.LastClockEvent()
			return event != nil && event.Message == message && logs.lines(level, line) > 0
		})), must.Sprint(message))
		return event
	}
	event := waitFor(structs.NodeClockEventDiffers, "WARN", "the clock of this node differs from that of the leader")
	must.StrContains(t, event.Details["difference"], " ahead")

	// The servers are away for a while.
	handler.down.Store(true)
	time.Sleep(time.Second)
	handler.behind.Store(0)
	handler.down.Store(false)
	waitFor(structs.NodeClockEventAgrees, "INFO", "the clock of this node agrees with that of the leader again")

	node, err := srv.State().NodeByID(nil, c1.NodeID())
	must.NoError(t, err)
	must.Len(t, 2, slices.DeleteFunc(slices.Clone(node.Events), func(e *structs.NodeEvent) bool {
		return e.Subsystem != structs.NodeEventSubsystemClock
	}))
	must.Eq(t, 1, logs.lines("WARN", "the clock of this node differs"))
}
