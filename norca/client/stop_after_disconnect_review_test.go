// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// lossyRPC is a network that can lose the answers to the heartbeats, let a
// number of heartbeats through and nothing else, or lose everything.
type lossyRPC struct {
	config.RPCHandler
	cut         atomic.Bool
	loseAnswers atomic.Bool
	heartbeats  atomic.Int32 // that get through while the network is cut
	gave        atomic.Int64 // what the servers gave with the last heartbeat
}

var errNoRoute = errors.New("no route to host")

func (l *lossyRPC) RPC(method string, args, reply any) error {
	isHeartbeat := method == "Node.UpdateStatus"
	if l.cut.Load() && !(isHeartbeat && l.heartbeats.Add(-1) >= 0) {
		return errNoRoute
	}
	err := l.RPCHandler.RPC(method, args, reply)
	if resp, ok := reply.(*structs.NodeUpdateResponse); ok && isHeartbeat && err == nil {
		l.gave.Store(int64(resp.HeartbeatTTL))
		if l.loseAnswers.Load() {
			return errNoRoute
		}
	}
	return err
}

// reviewClients starts the client under test behind net, and one more that
// takes the replacement.
func reviewClients(t *testing.T, s *norca.Server, net *lossyRPC, stopAfter time.Duration, change func(*structs.TaskGroup)) (*Client, *structs.Allocation, interfaces.AllocRunner) {
	t.Helper()
	net.RPCHandler = s
	c, stop := TestClient(t, func(c *config.Config) { c.RPCHandler = net })
	t.Cleanup(func() { _ = stop() })
	waitTilNodeReady(c, t)
	alloc := runStopAfterJob(t, s, stopAfter, change)
	ar, err := c.getAllocRunner(alloc.ID)
	must.NoError(t, err)

	other, stopOther := TestClient(t, func(c *config.Config) { c.RPCHandler = s })
	t.Cleanup(func() { _ = stopOther() })
	waitTilNodeReady(other, t)
	return c, alloc, ar
}

// noTwoRunning waits for the replacement of alloc, and fails when a task of
// alloc runs after it was made.
func noTwoRunning(t *testing.T, s *norca.Server, alloc *structs.Allocation, ar interfaces.AllocRunner) {
	t.Helper()
	var replaced time.Time
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return slices.ContainsFunc(stopAfterAllocs(t, s, alloc.Job), func(a *structs.Allocation) bool {
			replaced = time.Unix(0, a.CreateTime)
			return a.ID != alloc.ID
		})
	}), wait.Timeout(4*time.Minute), wait.Gap(20*time.Millisecond)))

	var ended time.Time
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		ended = time.Time{}
		for _, state := range ar.AllocState().TaskStates {
			if state.FinishedAt.IsZero() {
				return false
			}
			if state.FinishedAt.After(ended) {
				ended = state.FinishedAt
			}
		}
		return !ended.IsZero()
	}), wait.Timeout(4*time.Minute), wait.Gap(20*time.Millisecond)))
	over := ended.Sub(replaced)
	t.Logf("the tasks ended %v after the replacement was made", over)
	must.True(t, over <= 0, must.Sprintf("two allocations run for %v", over))
}

// The client sends a heartbeat before it is due, as it does at each change of
// the node and after any answer of the servers. The servers take it, and the
// network goes before their answer arrives. They count from that heartbeat,
// the client from the one before. 30 seconds is the shortest time between the
// heartbeats of 1500 clients.
func TestReview_StopAfterDisconnect_AnswerLost(t *testing.T) {
	ci.Parallel(t)
	s, _, cleanup := testServer(t, func(c *norca.Config) {
		c.MinHeartbeatTTL, c.HeartbeatGrace = 30*time.Second, 10*time.Second
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	net := &lossyRPC{}
	c, alloc, ar := reviewClients(t, s, net, time.Second, nil)

	told := func() time.Duration {
		c.heartbeatLock.Lock()
		defer c.heartbeatLock.Unlock()
		return c.heartbeatTTL
	}
	for told() < 57*time.Second {
		must.NoError(t, c.updateNodeStatus())
	}
	net.loseAnswers.Store(true)
	for ok := false; !ok; ok = time.Duration(net.gave.Load()) < 33*time.Second {
		must.Error(t, c.updateNodeStatus())
	}
	net.cut.Store(true)
	t.Logf("the client was told to wait %v, the servers wait %v", told(), time.Duration(net.gave.Load()))
	noTwoRunning(t, s, alloc, ar)
}

// The client is away until the servers have found its allocation lost, and is
// back for one heartbeat just before it would stop the allocation. The client
// counts from that heartbeat, the servers from when the allocation was lost.
func TestReview_StopAfterDisconnect_OneHeartbeatAfterTheLoss(t *testing.T) {
	ci.Parallel(t)
	s, _, cleanup := testServer(t, func(c *norca.Config) {
		c.MinHeartbeatTTL, c.HeartbeatGrace = 10*time.Second, 10*time.Second
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	const stopAfter = 30 * time.Second
	net := &lossyRPC{}
	c, alloc, ar := reviewClients(t, s, net, stopAfter, nil)

	net.cut.Store(true)
	stopAt := c.heartbeatStop.nextDue().Add(stopAfter)
	time.Sleep(time.Until(stopAt.Add(-3 * time.Second)))
	now, err := s.State().AllocByID(nil, alloc.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusLost, now.ClientStatus)
	net.heartbeats.Store(1)
	must.NoError(t, c.updateNodeStatus())
	noTwoRunning(t, s, alloc, ar)
}

// The network goes, and the node is drained before the servers have found it
// lost, as the node scaling does without a person. The client does not get the stop,
// so what replaces the allocation waits until its time is over.
func TestReview_StopAfterDisconnect_DrainWhileAway(t *testing.T) {
	ci.Parallel(t)
	s, _, cleanup := testServer(t, func(c *norca.Config) {
		c.MinHeartbeatTTL, c.HeartbeatGrace = 10*time.Second, 10*time.Second
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	net := &lossyRPC{}
	c, alloc, ar := reviewClients(t, s, net, 30*time.Second, nil)

	// the drain moves only what is healthy
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		now, err := s.State().AllocByID(nil, alloc.ID)
		return err == nil && now.DeploymentStatus.IsHealthy()
	}), wait.Timeout(time.Minute), wait.Gap(100*time.Millisecond)))
	net.cut.Store(true)
	must.NoError(t, s.RPC("Node.UpdateDrain", &structs.NodeUpdateDrainRequest{
		NodeID:        c.NodeID(),
		DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: 10 * time.Minute}},
		WriteRequest:  structs.WriteRequest{Region: "global"},
	}, &structs.NodeDrainUpdateResponse{}))
	noTwoRunning(t, s, alloc, ar)
}
