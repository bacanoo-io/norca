// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// A heartbeat that read the state before the leader gave the node up, and goes on after that,
// is not answered with a new time.
func TestHeartbeat_AfterTheLoss(t *testing.T) {
	ci.Parallel(t)

	for _, status := range []string{structs.NodeStatusDown, structs.NodeStatusDisconnected} {
		t.Run(status, func(t *testing.T) {
			ci.Parallel(t)
			s1, cleanup := TestServer(t, nil)
			defer cleanup()
			testutil.WaitForLeader(t, s1.RPC)

			node := mock.Node()
			node.Status = structs.NodeStatusReady
			must.NoError(t, s1.State().UpsertNode(structs.MsgTypeTestSetup, 1000, node))
			_, err := s1.heartbeat(node.ID)
			must.NoError(t, err)

			must.NoError(t, s1.State().UpdateNodeStatus(structs.MsgTypeTestSetup, 1001, node.ID, status, 0, nil))
			must.NoError(t, s1.clearHeartbeatTimer(node.ID))
			ttl, err := s1.heartbeat(node.ID)
			must.ErrorIs(t, err, errHeartbeatTooLate)
			must.Zero(t, ttl)
			s1.heartbeatTimersLock.Lock()
			defer s1.heartbeatTimersLock.Unlock()
			must.MapNotContainsKey(t, s1.heartbeatTimers, node.ID)
		})
	}
}

// The timer of a node that was given up can have fired twice: the heartbeat that set it anew
// came after the first time. When the second one is late, it does not take the time of the node
// that came back.
func TestHeartbeat_TimerOfBefore(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	h := s1.nodeHeartbeater
	h.heartbeatTimersLock.Lock()
	before := h.resetHeartbeatTimerLocked("node", time.Hour)
	before.end = time.Now()
	h.heartbeatTimersLock.Unlock()
	must.True(t, h.expired("node", before))

	h.heartbeatTimersLock.Lock()
	h.endLossLocked("node")
	timer := h.resetHeartbeatTimerLocked("node", time.Hour)
	h.heartbeatTimersLock.Unlock()

	must.False(t, h.expired("node", before))
	h.heartbeatTimersLock.Lock()
	defer h.heartbeatTimersLock.Unlock()
	must.MapEmpty(t, h.losses)
	must.True(t, h.heartbeatTimers["node"] == timer, must.Sprint("the node lost its time"))
}

// A heartbeat that comes in the moment in which the leader gives the node up is not
// answered with a new time: the node would count anew while its allocations are
// replaced.
func TestHeartbeat_InTheMomentOfTheLoss(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup := TestServer(t, func(c *Config) {
		c.MinHeartbeatTTL = 20 * time.Millisecond
		c.HeartbeatGrace = time.Millisecond
	})
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	const nodes, rounds = 8, 25
	var wg sync.WaitGroup
	var answered, refused, broken [nodes]int
	for i := range nodes {
		node := mock.Node()
		node.Status = structs.NodeStatusReady
		register := &structs.NodeRegisterRequest{Node: node, WriteRequest: structs.WriteRequest{Region: "global"}}
		must.NoError(t, s1.RPC("Node.Register", register, &structs.NodeUpdateResponse{}))

		wg.Go(func() {
			for range rounds {
				s1.heartbeatTimersLock.Lock()
				timer := s1.heartbeatTimers[node.ID]
				var end time.Time
				if timer != nil {
					end = timer.end
				}
				s1.heartbeatTimersLock.Unlock()
				time.Sleep(time.Until(end) + rand.N(time.Millisecond))

				req := &structs.NodeUpdateStatusRequest{NodeID: node.ID, Status: structs.NodeStatusReady,
					WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID}}
				var resp structs.NodeUpdateResponse
				sent := time.Now()
				if err := s1.RPC("Node.UpdateStatus", req, &resp); err != nil {
					refused[i]++
					continue
				}
				answered[i]++
				isLost := func() bool {
					got, err := s1.State().NodeByID(nil, node.ID)
					// On a slow computer the time can be over when the state is read.
					return time.Since(sent) < resp.HeartbeatTTL && (err != nil || got.Status == structs.NodeStatusDown)
				}
				lost := isLost()
				time.Sleep(10 * time.Millisecond) // less than the time that it was given
				if lost || isLost() {
					broken[i]++
				}
			}
		})
	}
	wg.Wait()

	sum := func(counts [nodes]int) (n int) {
		for _, c := range counts {
			n += c
		}
		return n
	}
	t.Logf("%d heartbeats answered, %d refused, %d answered for a node that was given up", sum(answered), sum(refused), sum(broken))
	must.Positive(t, sum(answered))
	must.Zero(t, sum(broken))
}

// A node that was given up can register: an agent that starts sends no heartbeat before that.
// The registration keeps the status, the drain and the eligibility, and only a node that was not
// given up gets a time. The heartbeat after it brings the node back.
func TestHeartbeat_RegisterAfterTheLoss(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	index := uint64(1000)
	for _, tc := range []struct {
		status, next string
		given        bool
	}{
		{structs.NodeStatusInit, structs.NodeStatusReady, true},
		{structs.NodeStatusReady, structs.NodeStatusReady, true},
		{structs.NodeStatusDown, structs.NodeStatusReady, false},
		{structs.NodeStatusDisconnected, structs.NodeStatusInit, false},
	} {
		for _, kind := range []string{"eligible", "ineligible", "drain"} {
			t.Run(tc.status+" "+kind, func(t *testing.T) {
				node := mock.Node()
				node.Status = tc.status
				switch kind {
				case "ineligible":
					node.SchedulingEligibility = structs.NodeSchedulingIneligible
				case "drain":
					node.DrainStrategy = &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}
					node.SchedulingEligibility = structs.NodeSchedulingIneligible
				}
				index++
				must.NoError(t, s1.State().UpsertNode(structs.MsgTypeTestSetup, index, node))
				write := structs.WriteRequest{Region: "global", AuthToken: node.SecretID}

				sent := node.Copy()
				sent.Status, sent.DrainStrategy, sent.SchedulingEligibility = structs.NodeStatusInit, nil, ""
				var resp structs.NodeUpdateResponse
				must.NoError(t, s1.RPC("Node.Register", &structs.NodeRegisterRequest{Node: sent, WriteRequest: write}, &resp))
				must.Eq(t, tc.given, resp.HeartbeatTTL > 0)
				got, err := s1.State().NodeByID(nil, node.ID)
				must.NoError(t, err)
				must.Eq(t, tc.status, got.Status)
				must.Eq(t, node.SchedulingEligibility, got.SchedulingEligibility)
				// Without an allocation the drain can have ended already
				must.Eq(t, kind == "drain", got.DrainStrategy != nil || got.LastDrain != nil)

				resp = structs.NodeUpdateResponse{}
				must.NoError(t, s1.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{
					NodeID: node.ID, Status: structs.NodeStatusReady, WriteRequest: write}, &resp))
				must.Positive(t, resp.HeartbeatTTL)
				got, err = s1.State().NodeByID(nil, node.ID)
				must.NoError(t, err)
				must.Eq(t, tc.next, got.Status)
				must.Eq(t, node.SchedulingEligibility, got.SchedulingEligibility)
			})
		}
	}
}

// A registration waits while the leader gives the node up, and is answered without a time. The
// client sends its heartbeat then, and does not wait for its next try to register.
func TestHeartbeat_RegisterInTheMomentOfTheLoss(t *testing.T) {
	ci.Parallel(t)

	for _, status := range []string{structs.NodeStatusDown, structs.NodeStatusDisconnected} {
		t.Run(status, func(t *testing.T) {
			ci.Parallel(t)
			s1, cleanup := TestServer(t, nil)
			defer cleanup()
			testutil.WaitForLeader(t, s1.RPC)

			node := mock.Node()
			node.Status = structs.NodeStatusReady
			must.NoError(t, s1.State().UpsertNode(structs.MsgTypeTestSetup, 1000, node))
			s1.heartbeatTimersLock.Lock()
			s1.beginLossLocked(node.ID)
			s1.heartbeatTimersLock.Unlock()

			var resp structs.NodeUpdateResponse
			registered := make(chan error, 1)
			go func() {
				registered <- s1.RPC("Node.Register", &structs.NodeRegisterRequest{Node: node.Copy(),
					WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID}}, &resp)
			}()
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
				got, err := s1.State().NodeByID(nil, node.ID)
				return err == nil && got.ModifyIndex != 1000
			}), wait.Timeout(time.Minute), wait.Gap(time.Millisecond)))

			must.NoError(t, s1.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{NodeID: node.ID, Status: status,
				WriteRequest: structs.WriteRequest{Region: "global", AuthToken: s1.getLeaderAcl()}}, &structs.NodeUpdateResponse{}))
			s1.heartbeatTimersLock.Lock()
			s1.endLossLocked(node.ID)
			s1.heartbeatTimersLock.Unlock()
			must.NoError(t, <-registered)
			must.Zero(t, resp.HeartbeatTTL)
		})
	}
}

// A registration has the status that the leader read before it. When the leader gave the node up
// meanwhile, or took it back, the status of the node in the state stays.
func TestFSM_RegisterKeepsTheStatus(t *testing.T) {
	ci.Parallel(t)
	all := []string{structs.NodeStatusInit, structs.NodeStatusReady, structs.NodeStatusDown, structs.NodeStatusDisconnected}
	for _, stored := range all {
		for _, sent := range all {
			t.Run(stored+" "+sent, func(t *testing.T) {
				fsm := testFSM(t)
				node := mock.Node()
				node.Status = stored
				fsmApply(t, fsm, structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node}, 1)

				again := node.Copy()
				again.Status, again.Name = sent, "renamed"
				fsmApply(t, fsm, structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: again}, 2)
				got, err := fsm.State().NodeByID(nil, node.ID)
				must.NoError(t, err)
				must.Eq(t, stored, got.Status)
				must.Eq(t, "renamed", got.Name)
				must.Len(t, 1, got.Events) // that it was registered
			})
		}
	}
}
