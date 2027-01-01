// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	cstate "github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/state"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/singleton"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// cutRPC is the network between a client and the servers. Once it is cut, no
// request and no answer gets through.
type cutRPC struct {
	config.RPCHandler
	cut atomic.Bool
}

func (c *cutRPC) RPC(method string, args, reply any) error {
	if c.cut.Load() {
		return errors.New("no route to host")
	}
	err := c.RPCHandler.RPC(method, args, reply)
	if c.cut.Load() {
		return errors.New("no route to host")
	}
	return err
}

func stopAfterServer(t *testing.T, minTTL time.Duration) *norca.Server {
	t.Helper()
	s, _, cleanup := testServer(t, func(c *norca.Config) {
		c.MinHeartbeatTTL, c.HeartbeatGrace = minTTL, 2*time.Second
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	return s
}

// runStopAfterJob starts one allocation, and returns it once it runs.
func runStopAfterJob(t *testing.T, s *norca.Server, stopAfter time.Duration, change func(*structs.TaskGroup)) *structs.Allocation {
	t.Helper()
	job := mock.Job()
	job.Constraints, job.Update = nil, structs.UpdateStrategy{}
	tg := job.TaskGroups[0]
	tg.Count, tg.Constraints, tg.Networks, tg.Services, tg.Update = 1, nil, nil, nil, nil
	tg.StopAfterClientDisconnect = &stopAfter
	task := tg.Tasks[0]
	task.Driver, task.Config = "mock_driver", map[string]any{"run_for": "10m"}
	task.Services, task.Constraints, task.Resources.Networks = nil, nil, nil
	task.Resources.CPU, task.Resources.MemoryMB = 20, 20
	if change != nil {
		change(tg)
	}
	testutil.WaitForRunning(t, s.RPC, job)
	allocs := stopAfterAllocs(t, s, job)
	must.Len(t, 1, allocs)
	return allocs[0]
}

func stopAfterAllocs(t *testing.T, s *norca.Server, job *structs.Job) []*structs.Allocation {
	t.Helper()
	allocs, err := s.State().AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	return allocs
}

// The heartbeats of a sound client are further apart than
// stop_after_client_disconnect: it stops nothing. Then it loses the servers,
// and has stopped the allocation, with all the delays of its tasks, before
// the servers start the next one.
func TestClient_StopAfterDisconnect(t *testing.T) {
	ci.Parallel(t)
	s := stopAfterServer(t, 5*time.Second)
	clients, nets := map[string]*Client{}, map[string]*cutRPC{}
	for range 2 {
		net := &cutRPC{RPCHandler: s}
		c, stop := TestClient(t, func(c *config.Config) { c.RPCHandler = net })
		defer func() { _ = stop() }()
		waitTilNodeReady(c, t)
		clients[c.NodeID()], nets[c.NodeID()] = c, net
	}
	alloc := runStopAfterJob(t, s, time.Second, func(tg *structs.TaskGroup) {
		tg.ShutdownDelay = pointer.Of(3 * time.Second)
		tg.Tasks[0].ShutdownDelay = 3 * time.Second
		side := tg.Tasks[0].Copy()
		side.Name, side.Lifecycle = "side", &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart, Sidecar: true}
		tg.Tasks = append(tg.Tasks, side)
	})
	c := clients[alloc.NodeID]
	ar, err := c.getAllocRunner(alloc.ID)
	must.NoError(t, err)

	for start := time.Now(); time.Since(start) < 15*time.Second; time.Sleep(100 * time.Millisecond) {
		must.Len(t, 1, stopAfterAllocs(t, s, alloc.Job), must.Sprint("the servers replaced an allocation of a sound client"))
		must.Eq(t, structs.AllocClientStatusRunning, ar.AllocState().ClientStatus,
			must.Sprintf("a sound client stopped its allocation after %v", time.Since(start)))
	}

	nets[alloc.NodeID].cut.Store(true)
	cut := time.Now()
	var replaced time.Time
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return slices.ContainsFunc(stopAfterAllocs(t, s, alloc.Job), func(a *structs.Allocation) bool {
			replaced = time.Unix(0, a.CreateTime)
			return a.ID != alloc.ID
		})
	}), wait.Timeout(3*time.Minute), wait.Gap(20*time.Millisecond)))
	must.True(t, ar.IsDestroyed(), must.Sprintf("two allocations run %v after the network went", replaced.Sub(cut)))
	t.Logf("replaced %v after the network went", replaced.Sub(cut))
}

// A client that restarts while the servers are away goes on with the count: it
// does not get the whole time again.
func TestClient_StopAfterDisconnect_Restart(t *testing.T) {
	ci.Parallel(t)
	s := stopAfterServer(t, 3*time.Second)
	net := &cutRPC{RPCHandler: s}
	c1, stop1 := TestClient(t, func(c *config.Config) {
		c.RPCHandler = net
		c.DevMode = false
	})
	defer func() { _ = stop1() }()
	waitTilNodeReady(c1, t)
	const stopAfter = 8 * time.Second
	alloc := runStopAfterJob(t, s, stopAfter, nil)

	net.cut.Store(true)
	c1.heartbeatLock.Lock()
	due := c1.lastHeartbeat().Add(c1.heartbeatTTL)
	c1.heartbeatLock.Unlock()
	time.Sleep(time.Until(due.Add(4 * time.Second)))
	must.NoError(t, c1.Shutdown())

	conf := c1.config.Copy()
	conf.PluginSingletonLoader = singleton.NewSingletonLoader(conf.Logger, conf.PluginLoader)
	c2, err := NewClient(conf, c1.consulCatalog, nil, c1.consulService, nil)
	must.NoError(t, err)
	started := time.Now()
	defer func() { _ = c2.Shutdown() }()
	ar, err := c2.getAllocRunner(alloc.ID)
	must.NoError(t, err)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(ar.IsDestroyed), wait.Timeout(40*time.Second), wait.Gap(20*time.Millisecond)))
	events := ar.AllocState().TaskStates["web"].Events
	kill := slices.IndexFunc(events, func(e *structs.TaskEvent) bool { return e.Type == structs.TaskKilling })
	must.NonNegative(t, kill, must.Sprint("the client did not stop the task"))
	killed, limit := time.Unix(0, events[kill].Time), due.Add(stopAfter)
	must.False(t, killed.Before(limit.Add(-time.Second)), must.Sprintf("the client stopped the allocation %v before the time", limit.Sub(killed)))
	// A client can need longer than the rest of the time to start
	if started.After(limit) {
		limit = started
	}
	must.Less(t, 3*time.Second, killed.Sub(limit), must.Sprint("the client stopped the allocation too late"))
}

// stopWatch runs the watch of a client with one allocation, until down is
// closed, and tells when the client stops it.
func stopWatch(t *testing.T, db state.StateDB, alloc *structs.Allocation, down chan struct{}) (*heartbeatStop, <-chan time.Time) {
	t.Helper()
	stopped := make(chan time.Time, 1)
	runner := &emptyAllocRunner{alloc: alloc, allocState: &cstate.State{}}
	h := newHeartbeatStop(func(string) (interfaces.AllocRunner, error) {
		return &destroyRecorder{emptyAllocRunner: runner, destroyed: func() { stopped <- time.Now() }}, nil
	}, func() (map[string]uint64, error) {
		return map[string]uint64{alloc.ID: alloc.AllocModifyIndex}, nil
	}, db, testlog.HCLogger(t), down)
	h.run()
	if h.shouldStop(alloc) { // as restoreState does
		must.NoError(t, h.stopAlloc(alloc.ID))
	} else {
		h.allocHook(alloc)
	}
	return h, stopped
}

func stopAfterAlloc(stopAfter time.Duration) *structs.Allocation {
	alloc := mock.Alloc()
	tg := alloc.Job.TaskGroups[0]
	tg.StopAfterClientDisconnect = &stopAfter
	tg.Tasks[0].KillTimeout = 15 * time.Second
	return alloc
}

// The client in virtual time, against the times of the servers. They get a
// heartbeat after sent, count the time that they give and the grace of 10
// seconds, find the allocation lost and wait as WaitClientStop says; the
// scheduler may be one second early. For all sizes of a region up to 10,000
// clients (20 ms each, up to twice that) the client stops nothing while its
// heartbeats come, however late in their time, and has stopped the allocation
// before the next one starts, also when it is down for a part of that time.
func TestHeartbeatStop_BeforeTheReplacement(t *testing.T) {
	const never = time.Duration(-1)
	for _, clients := range []int{100, 1000, 2000, 5000, 10000} {
		interval := max(10*time.Second, time.Duration(clients)*20*time.Millisecond)
		for _, ttl := range []time.Duration{interval, 2 * interval} {
			for _, stopAfter := range []time.Duration{time.Second, 20 * time.Second, 90 * time.Second, time.Hour} {
				for _, restart := range []time.Duration{never, ttl/2 + time.Second, ttl, ttl + stopAfter/2, ttl + stopAfter + time.Second} {
					t.Run(fmt.Sprintf("%d clients %v stop after %v restart %v", clients, ttl, stopAfter, restart), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							db, alloc := state.NewMemDB(testlog.HCLogger(t)), stopAfterAlloc(stopAfter)
							down := make(chan struct{})
							h, stopped := stopWatch(t, db, alloc, down)
							const latency = 200 * time.Millisecond
							var sent time.Time
							for range 5 {
								sent = time.Now()
								time.Sleep(latency)
								h.heartbeatOk(heartbeat{sent: sent, ttl: ttl, grace: 10 * time.Second})
								time.Sleep(ttl) // the next is sent this long after the answer
								must.Eq(t, 0, len(stopped), must.Sprint("a sound client stops its allocation"))
							}
							// one more, and then the network is gone
							sent = time.Now()
							time.Sleep(latency)
							h.heartbeatOk(heartbeat{sent: sent, ttl: ttl, grace: 10 * time.Second})

							started := sent
							if restart != never {
								time.Sleep(ttl / 2)
								synctest.Wait()
								must.Eq(t, 0, len(stopped))
								close(down)
								down = make(chan struct{})
								time.Sleep(time.Until(sent.Add(restart)))
								started = time.Now()
								_, stopped = stopWatch(t, db, alloc, down)
							}
							due := sent.Add(ttl + stopAfter)
							if due.Before(started) {
								due = started
							}
							at := <-stopped
							must.Eq(t, due, at)

							lost := sent.Add(ttl + 10*time.Second)
							alloc.ClientStatus = structs.AllocClientStatusLost
							alloc.AllocStates = []*structs.AllocState{{Field: structs.AllocStateFieldClientStatus,
								Value: structs.AllocClientStatusLost, Time: lost}}
							next := alloc.WaitClientStop().Add(-time.Second)
							gone := at.Add(alloc.Job.TaskGroups[0].Tasks[0].KillTimeout)
							must.True(t, gone.Before(next), must.Sprintf("two allocations run for %v", gone.Sub(next)))
							close(down)
						})
					})
				}
			}
		}
	}
}

// A process that was killed can need some seconds to end, and the client stops the sidecars only
// after the other tasks, and those after the leader. In virtual time each step ends 15 seconds
// after its kill_timeout, as long as the executor waits for it. Nothing runs beside the allocation
// then, as nothing of heartbeat_grace is needed for that.
func TestHeartbeatStop_KilledProcessesNeedTime(t *testing.T) {
	const ttl, grace, stopAfter, kill, late = 20 * time.Second, time.Second, 30 * time.Second, 5 * time.Second, 15 * time.Second
	leader := &structs.Task{Name: "leader", Leader: true, KillTimeout: kill}
	other := &structs.Task{Name: "other", KillTimeout: kill}
	sidecar := &structs.Task{Name: "sidecar", KillTimeout: kill,
		Lifecycle: &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart, Sidecar: true}}
	for _, tc := range []struct {
		name  string
		tasks []*structs.Task
		steps time.Duration
	}{
		{"one task", []*structs.Task{other}, 1},
		{"with a sidecar", []*structs.Task{other, sidecar}, 2},
		{"with a leader and a sidecar", []*structs.Task{leader, other, sidecar}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				alloc, down := stopAfterAlloc(stopAfter), make(chan struct{})
				defer close(down)
				alloc.Job.TaskGroups[0].Tasks = tc.tasks
				h, stopped := stopWatch(t, state.NewMemDB(testlog.HCLogger(t)), alloc, down)
				sent := time.Now()
				h.heartbeatOk(heartbeat{sent: sent, ttl: ttl, grace: grace}) // the last one
				gone := (<-stopped).Add(tc.steps * (kill + late))

				alloc.ClientStatus = structs.AllocClientStatusLost
				alloc.AllocStates = []*structs.AllocState{{Field: structs.AllocStateFieldClientStatus,
					Value: structs.AllocClientStatusLost, Time: sent.Add(ttl + grace)}}
				next := alloc.WaitClientStop()
				must.False(t, gone.After(next), must.Sprintf("two allocations run for %v", gone.Sub(next)))
			})
		})
	}
}

// Only the wall clock goes on while the client is down. When it was set back
// behind the last heartbeat, the client counts from its start.
func TestHeartbeatStop_RestartClockSetBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, start := state.NewMemDB(testlog.HCLogger(t)), time.Now()
		must.NoError(t, db.PutNodeRegistration(&cstructs.NodeRegistration{HasRegistered: true,
			HeartbeatSent: start.Add(24 * time.Hour), HeartbeatTTL: time.Minute}))
		down := make(chan struct{})
		defer close(down)
		_, stopped := stopWatch(t, db, stopAfterAlloc(30*time.Second), down)
		must.Eq(t, 30*time.Second, (<-stopped).Sub(start))
	})
}

// One failed task makes the status of the allocation failed. The others can run on, after a restart
// of the client for example, and are stopped in time all the same (Norca).
func TestHeartbeatStop_FailedTask(t *testing.T) {
	failed := &structs.TaskState{State: structs.TaskStateDead, Failed: true}
	for _, tc := range []struct {
		name  string
		other string
		stops bool
	}{
		{"the other task runs", structs.TaskStateRunning, true},
		{"the other task is still to start", structs.TaskStatePending, true},
		{"all tasks have ended", structs.TaskStateDead, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, stopped, down := time.Now(), make(chan time.Time, 1), make(chan struct{})
				defer close(down)
				alloc := stopAfterAlloc(30 * time.Second)
				runner := &destroyRecorder{
					emptyAllocRunner: &emptyAllocRunner{alloc: alloc, allocState: &cstate.State{
						ClientStatus: structs.AllocClientStatusFailed,
						TaskStates:   map[string]*structs.TaskState{"failed": failed, "other": {State: tc.other}},
					}},
					destroyed: func() { stopped <- time.Now() },
				}
				h := newHeartbeatStop(func(string) (interfaces.AllocRunner, error) { return runner, nil },
					func() (map[string]uint64, error) { return nil, nil }, state.NewMemDB(testlog.HCLogger(t)), testlog.HCLogger(t), down)
				h.run()
				h.allocHook(alloc)
				time.Sleep(time.Minute)
				synctest.Wait()
				if !tc.stops {
					must.Eq(t, 0, len(stopped))
					return
				}
				must.Eq(t, 1, len(stopped), must.Sprint("the task that runs is never stopped"))
				must.Eq(t, 30*time.Second, (<-stopped).Sub(start))
			})
		})
	}
}
