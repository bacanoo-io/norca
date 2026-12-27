// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/nsd"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/wrapper"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// startsOf counts the starts of each task.
func startsOf(ar *allocRunner) map[string]int {
	starts := make(map[string]int)
	for name, state := range ar.AllocState().TaskStates {
		starts[name] = 0
		for _, event := range state.Events {
			if event.Type == structs.TaskStarted {
				starts[name]++
			}
		}
	}
	return starts
}

func waitUntil(t *testing.T, check func() error) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(check),
		wait.Timeout(testutil.Timeout(20*time.Second)),
		wait.Gap(10*time.Millisecond),
	))
}

// TestAllocRunner_Restart_Ended restarts an allocation that has ended, or that
// is on its way out. The work of such an allocation may run somewhere else
// already, so the restart is refused and no task starts again.
func TestAllocRunner_Restart_Ended(t *testing.T) {
	ci.Parallel(t)

	main := func(runFor string, exitCode int) mock.LifecycleTaskDef {
		return mock.LifecycleTaskDef{Name: "main", RunFor: runFor, ExitCode: exitCode}
	}
	poststop := func(runFor string) mock.LifecycleTaskDef {
		return mock.LifecycleTaskDef{Name: "poststop", RunFor: runFor, Hook: structs.TaskLifecycleHookPoststop}
	}

	cases := []struct {
		name  string
		tasks []mock.LifecycleTaskDef
		stop  bool // the servers stop it
		// early restarts it while its poststop task still runs.
		early  bool
		status string
	}{
		{name: "complete", tasks: []mock.LifecycleTaskDef{main("10ms", 0)}, status: structs.AllocClientStatusComplete},
		{name: "failed", tasks: []mock.LifecycleTaskDef{main("10ms", 1)}, status: structs.AllocClientStatusFailed},
		{name: "stopped", tasks: []mock.LifecycleTaskDef{main("10m", 0), poststop("10ms")}, stop: true, status: structs.AllocClientStatusComplete},
		{name: "stopping", tasks: []mock.LifecycleTaskDef{main("10m", 0), poststop("2s")}, stop: true, early: true, status: structs.AllocClientStatusComplete},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)

			alloc := mock.LifecycleAllocFromTasks(tc.tasks)
			alloc.Job.Type = structs.JobTypeBatch
			group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
			group.RestartPolicy = &structs.RestartPolicy{Mode: structs.RestartPolicyModeFail}
			for _, task := range group.Tasks {
				task.RestartPolicy = group.RestartPolicy
			}

			conf, cleanup := testAllocRunnerConfig(t, alloc)
			defer cleanup()
			created, err := NewAllocRunner(conf)
			must.NoError(t, err)
			ar := created.(*allocRunner)
			defer destroy(ar)
			go ar.Run()

			waitForState := func(task, state string) {
				t.Helper()
				waitUntil(t, func() error {
					got := ar.AllocState().TaskStates[task]
					if got == nil || got.State != state {
						return fmt.Errorf("%s is not %s: %v", task, state, got)
					}
					return nil
				})
			}
			waitForEnd := func() {
				t.Helper()
				select {
				case <-ar.WaitCh():
				case <-time.After(testutil.Timeout(20 * time.Second)):
					t.Fatalf("the allocation does not end: %v", ar.AllocState().TaskStates)
				}
				// The last states of the tasks are stored just after the
				// end. Until then the allocation still counts as running.
				waitUntil(t, func() error {
					if got := ar.AllocState().ClientStatus; got != tc.status {
						return fmt.Errorf("the allocation is %s, not %s", got, tc.status)
					}
					return nil
				})
			}

			if tc.stop {
				waitForState("main", structs.TaskStateRunning)
				stopped := alloc.Copy()
				stopped.DesiredStatus = structs.AllocDesiredStatusStop
				ar.Update(stopped)
			}
			if tc.early {
				waitForState("poststop", structs.TaskStateRunning)
			} else {
				waitForEnd()
			}

			event := structs.NewTaskEvent(structs.TaskRestartSignal)
			must.EqError(t, ar.RestartAll(event), "restart of an alloc that should not run")
			must.EqError(t, ar.RestartRunning(event), "restart of an alloc that should not run")
			must.ErrorIs(t, ar.RestartTask("main", event), taskrunner.ErrTaskNotRunning)

			// A refused restart does not keep the allocation from its end.
			waitForEnd()
			ended := func() error {
				state := ar.AllocState()
				if state.ClientStatus != tc.status {
					return fmt.Errorf("the allocation is %s, not %s", state.ClientStatus, tc.status)
				}
				for _, task := range tc.tasks {
					if got := state.TaskStates[task.Name]; got.State != structs.TaskStateDead || got.Restarts != 0 {
						return fmt.Errorf("%s is %s after %d restarts", task.Name, got.State, got.Restarts)
					}
					if starts := startsOf(ar)[task.Name]; starts != 1 {
						return fmt.Errorf("%s started %d times", task.Name, starts)
					}
				}
				return nil
			}
			must.Wait(t, wait.ContinualSuccess(
				wait.ErrorFunc(ended),
				wait.Timeout(500*time.Millisecond),
				wait.Gap(50*time.Millisecond),
			))
		})
	}
}

// TestAllocRunner_CheckRestart_GroupAndTask has a native check that fails. The
// check of a group service restarts all tasks of the group, the check of a task
// service only its task. The check is watched again after a restart.
func TestAllocRunner_CheckRestart_GroupAndTask(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		// place puts the service where the case wants it.
		place func(group *structs.TaskGroup, service *structs.Service)
		// restarts is whether a task restarts with the check.
		restarts map[string]bool
	}{
		{
			name: "group service",
			place: func(group *structs.TaskGroup, service *structs.Service) {
				group.Services = []*structs.Service{service}
			},
			restarts: map[string]bool{"web": true, "neighbour": true},
		},
		{
			name: "task service",
			place: func(group *structs.TaskGroup, service *structs.Service) {
				service.TaskName = "web"
				group.Tasks[0].Services = []*structs.Service{service}
			},
			restarts: map[string]bool{"web": true, "neighbour": false},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)

			var failing atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if failing.Load() {
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer srv.Close()
			address, err := url.Parse(srv.URL)
			must.NoError(t, err)

			alloc := mock.LifecycleAllocFromTasks([]mock.LifecycleTaskDef{
				{Name: "web", RunFor: "10m"}, {Name: "neighbour", RunFor: "10m"},
			})
			alloc.Job.Type = structs.JobTypeService
			group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
			group.RestartPolicy = &structs.RestartPolicy{
				Attempts: 10, Interval: time.Hour, Delay: time.Millisecond, Mode: structs.RestartPolicyModeFail,
			}
			for _, task := range group.Tasks {
				task.RestartPolicy = group.RestartPolicy
			}
			tc.place(group, &structs.Service{
				Name:      "web",
				Provider:  structs.ServiceProviderNomad,
				Address:   address.Hostname(),
				PortLabel: address.Port(),
				Checks: []*structs.ServiceCheck{{
					Name:     "alive",
					Type:     structs.ServiceCheckHTTP,
					Path:     "/",
					Interval: 50 * time.Millisecond,
					Timeout:  5 * time.Second,
					// The grace time is the time that the test has after a
					// restart to let the check pass again.
					CheckRestart: &structs.CheckRestart{Limit: 1, Grace: 2 * time.Second},
				}},
			})

			conf, cleanup := testAllocRunnerConfig(t, alloc)
			defer cleanup()
			native := nsd.NewServiceRegistrationHandler(conf.Logger, &nsd.ServiceRegistrationHandlerCfg{
				Enabled:      true,
				RPCFn:        func(string, any, any) error { return nil },
				CheckWatcher: serviceregistration.NewCheckWatcher(conf.Logger, nsd.NewStatusGetter(conf.CheckStore)),
			})
			defer native.(*nsd.ServiceRegistrationHandler).Shutdown()
			conf.ServiceRegWrapper = wrapper.NewHandlerWrapper(conf.Logger, conf.Consul, native)

			created, err := NewAllocRunner(conf)
			must.NoError(t, err)
			ar := created.(*allocRunner)
			defer destroy(ar)
			go ar.Run()

			// settled waits for the state after so many failures of the check.
			settled := func(failures int) {
				t.Helper()
				waitUntil(t, func() error {
					states := ar.AllocState().TaskStates
					for name, restarts := range tc.restarts {
						want := 0
						if restarts {
							want = failures
						}
						got := states[name]
						if got == nil || got.State != structs.TaskStateRunning || int(got.Restarts) != want {
							return fmt.Errorf("%s does not run after %d restarts: %v", name, want, got)
						}
					}
					return nil
				})
			}
			passes := func() {
				t.Helper()
				waitUntil(t, func() error {
					statuses := conf.CheckStore.Snapshot()
					if len(statuses) != 1 {
						return fmt.Errorf("%d checks, not 1", len(statuses))
					}
					for _, status := range statuses {
						if status != string(structs.CheckSuccess) {
							return fmt.Errorf("the check is %s", status)
						}
					}
					return nil
				})
			}

			settled(0)
			passes()
			for failures := 1; failures <= 2; failures++ {
				failing.Store(true)
				settled(failures)
				failing.Store(false)
				passes()
			}

			for name, restarts := range tc.restarts {
				var reasons []string
				for _, event := range ar.AllocState().TaskStates[name].Events {
					if event.Type == structs.TaskRestartSignal {
						reasons = append(reasons, event.RestartReason)
					}
				}
				if !restarts {
					must.SliceEmpty(t, reasons)
					must.Eq(t, 1, startsOf(ar)[name])
					continue
				}
				const reason = `healthcheck: check "alive" unhealthy`
				must.Eq(t, []string{reason, reason}, reasons)
				must.Eq(t, 3, startsOf(ar)[name])
			}
		})
	}
}
