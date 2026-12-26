// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	regmock "github.com/bacanoo-io/norca/norca/client/serviceregistration/mock"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/wrapper"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// silentServers never answer once they are gone.
type silentServers struct {
	*regmock.ServiceRegistrationHandler
	gone   atomic.Bool
	answer chan struct{}
	asked  atomic.Int32
}

func (s *silentServers) wait() {
	if s.gone.Load() {
		s.asked.Add(1)
		<-s.answer
	}
}

func (s *silentServers) RegisterWorkload(w *serviceregistration.WorkloadServices) error {
	s.wait()
	return s.ServiceRegistrationHandler.RegisterWorkload(w)
}

func (s *silentServers) RemoveWorkload(w *serviceregistration.WorkloadServices) {
	s.wait()
	s.ServiceRegistrationHandler.RemoveWorkload(w)
}

func (s *silentServers) RPC(string, any, any) error {
	s.wait()
	return nil
}

// silentAlloc has a leader, a task, a sidecar and a group shutdown_delay of one second, all with
// services of the servers.
func silentAlloc() *structs.Allocation {
	services := func(name string) []*structs.Service {
		return []*structs.Service{{Name: name, Provider: structs.ServiceProviderNomad, AddressMode: "auto"}}
	}
	alloc := mock.Alloc()
	tg := alloc.Job.TaskGroups[0]
	tg.ShutdownDelay, tg.Services = pointer.Of(time.Second), services("group")
	main := tg.Tasks[0]
	main.Driver, main.Config, main.Services = "mock_driver", map[string]any{"run_for": "10m"}, services("main")
	leader, side := main.Copy(), main.Copy()
	leader.Name, leader.Leader, leader.Services = "leader", true, services("leader")
	side.Name, side.Services = "side", services("side")
	side.Lifecycle = &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart, Sidecar: true}
	tg.Tasks = append(tg.Tasks, leader, side)
	res := alloc.AllocatedResources.Tasks[main.Name]
	alloc.AllocatedResources.Tasks[leader.Name], alloc.AllocatedResources.Tasks[side.Name] = res.Copy(), res.Copy()
	return alloc
}

// The client stops an allocation because it is disconnected. The servers do not answer, whatever
// is asked: the tasks end in the time of their delays. The same when a stop, or the restart of a
// task, waits for them already. The services go once the servers answer again.
func TestAllocRunner_DestroyDisconnected(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name   string
		before func(*testing.T, *allocRunner)
	}{
		{name: "running", before: func(*testing.T, *allocRunner) {}},
		{name: "a stop waits for the servers", before: func(_ *testing.T, ar *allocRunner) {
			stop := ar.Alloc().Copy()
			stop.DesiredStatus = structs.AllocDesiredStatusStop
			ar.Update(stop)
		}},
		{name: "a destroy waits for the servers", before: func(_ *testing.T, ar *allocRunner) { ar.Destroy() }},
		{name: "a restart waits for the servers", before: func(_ *testing.T, ar *allocRunner) {
			go func() { _ = ar.RestartAll(structs.NewTaskEvent(structs.TaskRestartSignal)) }()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conf, cleanup := testAllocRunnerConfig(t, silentAlloc())
			defer cleanup()
			servers := &silentServers{ServiceRegistrationHandler: regmock.NewServiceRegistrationHandler(conf.Logger), answer: make(chan struct{})}
			conf.ServiceRegWrapper = wrapper.NewHandlerWrapper(conf.Logger, servers.ServiceRegistrationHandler, servers)
			conf.RPCClient = servers
			runner, err := NewAllocRunner(conf)
			must.NoError(t, err)
			ar := runner.(*allocRunner)
			go ar.Run()
			WaitForClientState(t, ar, structs.AllocClientStatusRunning)
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(servers.GetOps()) == 4 }),
				wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))

			servers.gone.Store(true)
			tc.before(t, ar)
			time.Sleep(500 * time.Millisecond)
			start := time.Now()
			ar.DestroyDisconnected()
			ended := func() bool {
				for _, state := range ar.AllocState().TaskStates {
					if state.State != structs.TaskStateDead {
						return false
					}
				}
				return true
			}
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(ended), wait.Timeout(4*time.Second), wait.Gap(10*time.Millisecond)),
				must.Sprint("the tasks wait for the servers"))
			t.Logf("the tasks ended after %v", time.Since(start))
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(ar.IsDestroyed), wait.Timeout(10*time.Second)))

			close(servers.answer)
			removed := func() bool {
				names := map[string]bool{}
				for _, op := range servers.GetOps() {
					if op.Op == "remove" {
						names[op.Name] = true
					}
				}
				return len(names) == 4
			}
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(removed), wait.Timeout(5*time.Second), wait.Gap(10*time.Millisecond)),
				must.Sprint("a service stays"))
		})
	}
}

// Before the tasks have ended a request ends for its caller when the client is disconnected, also
// one that waits already. After that it takes its time.
func TestServersGone_Call(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, start := newServersGone(), time.Now()
		slow := func() error { time.Sleep(time.Minute); return nil }
		must.NoError(t, s.call(slow))
		must.Eq(t, time.Minute, time.Since(start))

		time.AfterFunc(time.Second, s.stopWaiting)
		start = time.Now()
		must.ErrorIs(t, s.call(slow), errServersGone)
		must.Eq(t, time.Second, time.Since(start))
		must.ErrorIs(t, s.call(slow), errServersGone)
		must.Eq(t, time.Second, time.Since(start))

		close(s.ended)
		start = time.Now()
		must.NoError(t, s.call(slow))
		must.Eq(t, time.Minute, time.Since(start))
	})
}
