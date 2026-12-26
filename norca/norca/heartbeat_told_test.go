// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A node sends heartbeats before they are due, and gets less time for some than for the one
// before. It may not know of any of these answers but one. Whichever that is, the leader, or a new
// one, does not mark the node before the end of it and the grace. The loss is found as soon as
// before: at most twice the interval and the grace after the last heartbeat, or after the election.
func TestHeartbeat_NeverForward(t *testing.T) {
	for _, clients := range []int{100, 1000, 2000, 5000, 10000} {
		for _, newLeader := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d clients new leader %v", clients, newLeader), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := newBeatFleet(t, 0)
					grace := f.srv.config.HeartbeatGrace
					interval := max(10*time.Second, time.Duration(clients)*20*time.Millisecond)
					must.Eq(t, interval, f.srv.heartbeatInterval(clients))
					f.srv.config.MinHeartbeatTTL = interval // as with that many nodes
					r := rand.New(rand.NewPCG(uint64(clients), 1))
					for range 100 {
						id := uuid.Generate()
						f.index++
						must.NoError(t, f.srv.State().UpsertNode(structs.MsgTypeTestSetup, f.index, &structs.Node{ID: id, SecretID: uuid.Generate(), Name: id,
							Datacenter: "dc1", NodePool: structs.NodePoolDefault, Status: structs.NodeStatusReady, StatusUpdatedAt: time.Now().Unix()}))
						f.l.Lock()
						f.lost[id] = true
						f.l.Unlock()

						var told, last time.Time
						beat := func() {
							ttl, err := f.srv.resetHeartbeatTimer(id)
							must.NoError(t, err)
							last = time.Now()
							if end := last.Add(ttl); end.After(told) {
								told = end
							}
						}
						for range 1 + r.IntN(4) {
							beat()
							time.Sleep(time.Duration(r.Int64N(int64(interval))))
						}
						if newLeader {
							f.newLeader()
							last = time.Now()
							time.Sleep(time.Duration(r.Int64N(int64(interval / 2))))
							beat()
						}
						time.Sleep(3*interval + grace)
						f.l.Lock()
						marked := f.down[id]
						f.l.Unlock()
						must.False(t, marked.IsZero())
						must.False(t, marked.Before(told.Add(grace)), must.Sprintf("marked %v before the end of an answer", told.Add(grace).Sub(marked)))
						must.False(t, marked.After(last.Add(2*interval+grace)), must.Sprintf("marked %v after the last heartbeat", marked.Sub(last)))
					}
				})
			})
		}
	}
}

// A heartbeat comes in the moment in which the timer of the node fires. The node was told to go
// on, so it is not marked.
func TestHeartbeat_RenewedWhileItFires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBeatFleet(t, 0)
		f.srv.heartbeatTimersLock.Lock()
		timer := f.srv.resetHeartbeatTimerLocked("node", time.Second)
		f.srv.heartbeatTimersLock.Unlock()
		must.False(t, f.srv.expired("node", timer))
		time.Sleep(time.Second - 1)
		_, err := f.srv.resetHeartbeatTimer("node")
		must.NoError(t, err)
		time.Sleep(time.Second)
		must.False(t, f.srv.expired("node", timer))
		_, ok := heartbeatTimerOf(f.srv, "node")
		must.True(t, ok)
	})
}
