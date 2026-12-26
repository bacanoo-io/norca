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
)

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

	const nodes, rounds = 8, 60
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
				if err := s1.RPC("Node.UpdateStatus", req, &structs.NodeUpdateResponse{}); err != nil {
					refused[i]++
					continue
				}
				answered[i]++
				time.Sleep(10 * time.Millisecond) // less than the time that it was given
				got, err := s1.State().NodeByID(nil, node.ID)
				if err != nil || got.Status == structs.NodeStatusDown {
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
