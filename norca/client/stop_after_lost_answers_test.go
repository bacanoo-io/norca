// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	cstate "github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/state"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// beatServers are the servers of a region in virtual time: when they find the node lost, and what
// they answer. norca.TestHeartbeat_NeverForward has the same rule with their own code.
type beatServers struct {
	interval, grace time.Duration
	told            time.Time // the latest end of an answer
	index           uint64    // at which the allocation changed last
	lost            time.Time // when the allocation was lost, zero as long as it was not
}

// at brings the servers to now.
func (s *beatServers) at(now time.Time) {
	if end := s.told.Add(s.grace); s.lost.IsZero() && now.After(end) {
		s.lost = end
		s.index++
	}
}

func (s *beatServers) heartbeat(r *rand.Rand) time.Duration {
	s.at(time.Now())
	ttl := s.interval + time.Duration(r.Int64N(int64(s.interval)))
	if end := time.Now().Add(ttl); end.After(s.told) {
		s.told = end
	}
	return ttl
}

// fleetRunner runs the allocation. The stop takes the kill_timeout of its task.
type fleetRunner struct {
	*emptyAllocRunner
	stopped time.Time
}

func (r *fleetRunner) DestroyDisconnected() { r.stop() }

func (r *fleetRunner) stop() {
	r.allocLock.Lock()
	defer r.allocLock.Unlock()
	if r.stopped.IsZero() {
		r.stopped = time.Now()
	}
}

func (r *fleetRunner) stoppedAt() time.Time {
	r.allocLock.RLock()
	defer r.allocLock.RUnlock()
	return r.stopped
}

// A client on a bad network, with the code of the client and in virtual time. Heartbeats come
// before they are due and when they are, requests get lost, and answers. The network goes away for
// a time, comes back for a moment, long enough for some heartbeats and not always for the list of
// the allocations, and goes again. The client restarts meanwhile. It never runs the allocation when
// the servers start the next one, and never stops it when the servers have not lost it and still
// answer.
func TestHeartbeatStop_LostAnswers(t *testing.T) {
	var returns, restarts int
	for _, clients := range []int{100, 1000, 2000, 5000, 10000} {
		for _, stopAfter := range []time.Duration{time.Second, 20 * time.Second, 90 * time.Second, time.Hour} {
			for seed := range uint64(10) {
				t.Run(fmt.Sprintf("%d clients stop after %v seed %d", clients, stopAfter, seed), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						returned, restarted := lostAnswers(t, clients, stopAfter, rand.New(rand.NewPCG(seed, uint64(clients))))
						if returned {
							returns++
						}
						if restarted {
							restarts++
						}
					})
				})
			}
		}
	}
	t.Logf("of 200 clients %d came back after the servers had lost the allocation, and %d restarted", returns, restarts)
	must.Greater(t, 30, returns)
	must.Greater(t, 30, restarts)
}

func lostAnswers(t *testing.T, clients int, stopAfter time.Duration, r *rand.Rand) (returned, restarted bool) {
	const latency = 100 * time.Millisecond
	servers := &beatServers{interval: max(10*time.Second, time.Duration(clients)*20*time.Millisecond), grace: 10 * time.Second, index: 1}
	servers.told = time.Now().Add(servers.interval) // the registration
	alloc := stopAfterAlloc(stopAfter)
	alloc.AllocModifyIndex = 1
	runner := &fleetRunner{emptyAllocRunner: &emptyAllocRunner{alloc: alloc, allocState: &cstate.State{}}}
	db := state.NewMemDB(testlog.HCLogger(t))

	// The network: away, or for the lists only, or loses a part of what is sent in each way.
	var lock sync.Mutex
	away, lists, bad, noAnswer := false, true, 0.0, false
	listRand := rand.New(rand.NewPCG(r.Uint64(), 1)) // the client asks from a goroutine of its own
	list := func() (map[string]uint64, error) {
		time.Sleep(latency)
		lock.Lock()
		defer lock.Unlock()
		if away || !lists || listRand.Float64() < bad {
			return nil, errors.New("no route to host")
		}
		servers.at(time.Now())
		return map[string]uint64{alloc.ID: servers.index}, nil
	}
	var h *heartbeatStop
	var down chan struct{}
	start := func() {
		down = make(chan struct{})
		h = newHeartbeatStop(func(string) (interfaces.AllocRunner, error) { return runner, nil }, list, db, testlog.HCLogger(t), down)
		h.run()
		if h.shouldStop(alloc) {
			must.NoError(t, h.stopAlloc(alloc.ID))
		} else {
			h.allocHook(alloc)
		}
	}

	// beat sends one heartbeat, and returns when the next is due.
	beat := func() time.Time {
		sent := time.Now()
		time.Sleep(latency / 2)
		lock.Lock()
		ttl, ok := time.Duration(0), !away && r.Float64() >= bad
		if ok {
			ttl = servers.heartbeat(r)
			ok = !noAnswer && r.Float64() >= bad // else the answer is lost
			if !servers.lost.IsZero() && ok {
				returned = true
			}
		}
		lock.Unlock()
		time.Sleep(latency / 2)
		if !ok {
			return time.Now().Add(time.Second + time.Duration(r.Int64N(int64(time.Second))))
		}
		h.heartbeatOk(heartbeat{sent: sent, ttl: ttl, grace: servers.grace})
		return time.Now().Add(ttl)
	}
	// during beats for that long. Some heartbeats come before they are due.
	during := func(d time.Duration, early float64) {
		for end := time.Now().Add(d); time.Now().Before(end); {
			next := beat()
			if r.Float64() < early {
				next = time.Now().Add(time.Duration(r.Int64N(int64(max(time.Second, time.Until(next))))))
			}
			if next.After(end) {
				next = end
			}
			time.Sleep(time.Until(next))
		}
	}
	network := func(isAway, hasLists bool, loses float64) {
		lock.Lock()
		defer lock.Unlock()
		away, lists, bad = isAway, hasLists, loses
	}

	start()
	defer func() { close(down) }()
	during(5*servers.interval, 0.3) // all is well
	must.True(t, runner.stoppedAt().IsZero(), must.Sprint("a sound client stopped its allocation"))
	network(false, true, 0.5) // the answers get lost
	during(time.Duration(r.Int64N(int64(2*servers.interval))), 0.5)
	network(false, true, 0)
	beat()
	lock.Lock()
	noAnswer = true // and then all of them, just before the network goes
	lock.Unlock()
	during(time.Duration(r.Int64N(int64(5*time.Second))), 1)
	lock.Lock()
	noAnswer = false
	lock.Unlock()
	for range r.IntN(4) {
		network(true, true, 0)
		during(time.Duration(r.Int64N(int64(2*servers.interval+servers.grace+stopAfter))), 0)
		if r.IntN(2) == 0 && runner.stoppedAt().IsZero() {
			h.lock.RLock()
			stopIn := time.Until(h.stopAtLocked(h.allocs[alloc.ID]))
			h.lock.RUnlock()
			close(down)
			restarted = true
			// While the client is down nobody stops the allocation, so it is back in time.
			time.Sleep(min(stopIn, time.Duration(r.Int64N(int64(servers.interval)))))
			start()
		}
		network(false, r.IntN(2) == 0, 0.3)
		during(time.Duration(r.Int64N(int64(5*time.Second))), 0.8)
	}
	network(true, true, 0)
	time.Sleep(4*servers.interval + servers.grace + stopAfter + time.Minute)
	synctest.Wait()

	servers.at(time.Now())
	stopped := runner.stoppedAt()
	must.False(t, stopped.IsZero(), must.Sprint("the client never stopped the allocation"))
	must.False(t, servers.lost.IsZero())
	alloc = alloc.Copy()
	alloc.ClientStatus = structs.AllocClientStatusLost
	alloc.AllocStates = []*structs.AllocState{{Field: structs.AllocStateFieldClientStatus,
		Value: structs.AllocClientStatusLost, Time: servers.lost}}
	next := alloc.WaitClientStop().Add(-time.Second) // the scheduler can be early
	gone := stopped.Add(alloc.Job.TaskGroups[0].Tasks[0].KillTimeout)
	must.True(t, !gone.After(next), must.Sprintf("two allocations run for %v", gone.Sub(next)))
	return returned, restarted
}

// The servers answer one heartbeat after they have lost the allocation. The client does not count
// from it, as long as it cannot ask for its allocations. When they say that nothing changed for the
// allocation, it does.
func TestHeartbeatStop_LateAnswer(t *testing.T) {
	const ttl, grace, stopAfter = 20 * time.Second, 10 * time.Second, time.Minute
	for _, tc := range []struct {
		name  string
		index uint64
		err   error
		moved bool // the count begins anew
	}{
		{name: "still to run", index: 7, moved: true},
		{name: "changed", index: 8},
		{name: "no answer", err: errors.New("no route to host")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				alloc := stopAfterAlloc(stopAfter)
				alloc.AllocModifyIndex = 7
				runner := &fleetRunner{emptyAllocRunner: &emptyAllocRunner{alloc: alloc, allocState: &cstate.State{}}}
				down := make(chan struct{})
				db := state.NewMemDB(testlog.HCLogger(t))
				h := newHeartbeatStop(func(string) (interfaces.AllocRunner, error) { return runner, nil },
					func() (map[string]uint64, error) { return map[string]uint64{alloc.ID: tc.index}, tc.err },
					db, testlog.HCLogger(t), down)
				h.run()
				h.heartbeatOk(heartbeat{sent: time.Now(), ttl: ttl, grace: grace})
				h.allocHook(alloc)
				first := time.Now()
				time.Sleep(ttl + grace + time.Second)
				late := time.Now()
				h.heartbeatOk(heartbeat{sent: late, ttl: ttl, grace: grace})
				synctest.Wait()

				count := first
				if tc.moved {
					count = late
				}
				reg, err := db.GetNodeRegistration()
				must.NoError(t, err)
				must.True(t, count.Equal(reg.HeartbeatSent), must.Sprint("a restart counts from another heartbeat"))
				time.Sleep(5 * time.Minute)
				must.Eq(t, count.Add(ttl+stopAfter), runner.stoppedAt())
				close(down)
			})
		})
	}
}

// Once the last allocation of the kind has ended, the heartbeats are not stored any more.
func TestHeartbeatStop_StoresNothingAfterTheLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		alloc := stopAfterAlloc(time.Minute)
		runner := &fleetRunner{emptyAllocRunner: &emptyAllocRunner{alloc: alloc, allocState: &cstate.State{ClientStatus: structs.AllocClientStatusRunning}}}
		down := make(chan struct{})
		db := state.NewMemDB(testlog.HCLogger(t))
		h := newHeartbeatStop(func(string) (interfaces.AllocRunner, error) { return runner, nil }, nil, db, testlog.HCLogger(t), down)
		h.run()
		stored := func() time.Time {
			h.heartbeatOk(heartbeat{sent: time.Now(), ttl: time.Minute, grace: time.Minute})
			synctest.Wait()
			reg, err := db.GetNodeRegistration()
			must.NoError(t, err)
			if reg == nil {
				return time.Time{}
			}
			return reg.HeartbeatSent
		}
		must.True(t, stored().IsZero())
		h.allocHook(alloc)
		time.Sleep(10 * time.Second)
		last := time.Now()
		must.True(t, last.Equal(stored()))
		runner.allocLock.Lock()
		runner.allocState.ClientStatus = structs.AllocClientStatusComplete
		runner.allocLock.Unlock()
		time.Sleep(10 * time.Second)
		must.True(t, last.Equal(stored()), must.Sprint("stored without an allocation that needs it"))
		close(down)
	})
}

// hangingDB is on a disk that does not answer.
type hangingDB struct {
	state.StateDB
	answer chan struct{}
}

func (d *hangingDB) PutNodeRegistration(*cstructs.NodeRegistration) error {
	<-d.answer
	return nil
}

// A disk that hangs holds back neither the heartbeats nor the stop.
func TestHeartbeatStop_HangingDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := &hangingDB{StateDB: state.NewMemDB(testlog.HCLogger(t)), answer: make(chan struct{})}
		down := make(chan struct{})
		h, stopped := stopWatch(t, db, stopAfterAlloc(time.Minute), down)
		start := time.Now()
		for range 3 {
			h.heartbeatOk(heartbeat{sent: time.Now(), ttl: 10 * time.Second, grace: 10 * time.Second})
			time.Sleep(10 * time.Second)
		}
		must.Eq(t, 30*time.Second, time.Since(start))
		must.Eq(t, 90*time.Second, (<-stopped).Sub(start))
		close(db.answer)
		close(down)
	})
}
