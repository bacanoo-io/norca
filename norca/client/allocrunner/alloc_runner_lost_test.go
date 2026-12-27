// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shoenig/test"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	trstate "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// lookingDrivers gives the mock driver, with an answer to what is left of each task. A task
// without an answer has a driver that cannot look.
type lookingDrivers struct {
	drivermanager.Manager
	stop func(task string) (found bool, err error)
	caps func(*drivers.Capabilities)

	mu    sync.Mutex
	calls []string
}

func (m *lookingDrivers) Dispense(name string) (drivers.DriverPlugin, error) {
	d, err := m.Manager.Dispense(name)
	if err != nil || m.stop == nil {
		return &callsDriver{DriverPlugin: d, m: m}, err
	}
	return &lookingDriver{callsDriver{DriverPlugin: d, m: m}}, nil
}

func (m *lookingDrivers) call(what string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, what)
}

func (m *lookingDrivers) called(prefix string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(m.calls), func(c string) bool { return !strings.HasPrefix(c, prefix) })
}

type callsDriver struct {
	drivers.DriverPlugin
	m *lookingDrivers
}

func (d *callsDriver) StartTask(cfg *drivers.TaskConfig) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	d.m.call("start " + cfg.Name)
	return d.DriverPlugin.StartTask(cfg)
}

func (d *callsDriver) Capabilities() (*drivers.Capabilities, error) {
	caps, err := d.DriverPlugin.Capabilities()
	if err == nil && d.m.caps != nil {
		caps = pointer.Copy(caps)
		d.m.caps(caps)
	}
	return caps, err
}

type lookingDriver struct{ callsDriver }

func (d *lookingDriver) StopLeftover(_ context.Context, start *drivers.TaskStart, _ time.Duration, _ string) (bool, error) {
	if !start.StateLost {
		return false, errors.New("the driver is not told that the state is lost")
	}
	d.m.call("stop " + start.Name)
	return d.m.stop(start.Name)
}

// lostAlloc returns an allocation as the servers have it: its task runs, and one that prepared
// it has ended.
func lostAlloc() *structs.Allocation {
	alloc := mock.Alloc()
	tg := alloc.Job.TaskGroups[0]
	tg.Services, tg.Tasks[0].Services = nil, nil
	tg.Tasks[0].Driver, tg.Tasks[0].Config = "mock_driver", map[string]any{"run_for": "1h"}
	init := tg.Tasks[0].Copy()
	init.Name, init.Lifecycle = "init", &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart}
	init.Config = map[string]any{"run_for": "50ms"}
	tg.Tasks = append(tg.Tasks, init)
	alloc.AllocatedResources.Tasks["init"] = alloc.AllocatedResources.Tasks["web"].Copy()
	alloc.ClientStatus = structs.AllocClientStatusRunning
	begin := time.Now().Add(-time.Hour)
	alloc.TaskStates = map[string]*structs.TaskState{
		"web": {State: structs.TaskStateRunning, StartedAt: begin, Restarts: 2,
			Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskStarted)}},
		"init": {State: structs.TaskStateDead, StartedAt: begin, FinishedAt: begin.Add(time.Second),
			Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskStarted), structs.NewTaskEvent(structs.TaskTerminated)}},
	}
	return alloc
}

// lostRunner returns a runner that is not started yet of an allocation whose state is lost.
func lostRunner(t *testing.T, alloc *structs.Allocation, stop func(task string) (bool, error)) (*allocRunner, *lookingDrivers, *config.AllocRunnerConfig) {
	t.Helper()
	conf, cleanup := testAllocRunnerConfig(t, alloc)
	t.Cleanup(cleanup)
	ar, m := lostRunnerOf(t, conf, stop)
	return ar, m, conf
}

func lostRunnerOf(t *testing.T, conf *config.AllocRunnerConfig, stop func(task string) (bool, error)) (*allocRunner, *lookingDrivers) {
	t.Helper()
	m := &lookingDrivers{Manager: conf.DriverManager, stop: stop}
	conf.DriverManager, conf.StateDB, conf.StateLost = m, cstate.NewMemDB(conf.Logger), true
	ar, err := NewAllocRunner(conf)
	must.NoError(t, err)
	return ar.(*allocRunner), m
}

// makeDirectory makes the directory of the allocation, which was not lost with the state.
func makeDirectory(t *testing.T, conf *config.AllocRunnerConfig) {
	t.Helper()
	must.NoError(t, os.MkdirAll(filepath.Join(conf.ClientConfig.AllocDir, conf.Alloc.ID), 0o755))
}

func waitForEnd(t *testing.T, ar *allocRunner) {
	t.Helper()
	select {
	case <-ar.WaitCh():
	case <-time.After(30 * time.Second):
		t.Fatal("the runner did not end")
	}
	// The state of the runner follows that of its tasks a little later
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		for _, state := range ar.AllocState().TaskStates {
			if state.State != structs.TaskStateDead {
				return false
			}
		}
		return true
	}), wait.Timeout(10*time.Second), wait.Gap(5*time.Millisecond)))
}

// restoreText is the text of the events that say what became of the lost task.
func restoreText(ar *allocRunner, task string) string {
	var texts []string
	for _, event := range ar.AllocState().TaskStates[task].Events {
		if event.Type == structs.TaskRestoreFailed {
			texts = append(texts, event.DisplayMessage)
		}
	}
	return strings.Join(texts, "; ")
}

// The processes of a task whose state is lost end before it starts again. Tasks that had ended
// do not run again while their files are there, as after a restart of the machine.
func TestAllocRunner_StateLost_RunsAgain(t *testing.T) {
	ci.Parallel(t)
	for _, found := range []bool{true, false} {
		alloc := lostAlloc()
		alloc.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
		conf, cleanup := testAllocRunnerConfig(t, alloc)
		t.Cleanup(cleanup)
		makeDirectory(t, conf)
		ar, m := lostRunnerOf(t, conf, func(string) (bool, error) {
			time.Sleep(50 * time.Millisecond)
			return found, nil
		})
		must.Eq(t, structs.AllocClientStatusPending, ar.AllocState().ClientStatus)
		go ar.Run()
		WaitForClientState(t, ar, structs.AllocClientStatusRunning)
		must.Eq(t, []string{"stop web", "start web"}, m.called(""))
		must.StrContains(t, restoreText(ar, "web"), "starts again")
		must.Eq(t, found, strings.Contains(restoreText(ar, "web"), "is stopped"))
		state := ar.AllocState()
		must.Eq(t, 2, state.TaskStates["web"].Restarts)
		must.True(t, state.DeploymentStatus.IsHealthy())

		// What ran before does not count any more
		ar.Destroy()
		<-ar.DestroyCh()
		must.Eq(t, structs.AllocClientStatusComplete, ar.AllocState().ClientStatus)
	}
}

// Nothing is started beside a process that may still run.
func TestAllocRunner_StateLost_NotSure(t *testing.T) {
	ci.Parallel(t)
	for name, stop := range map[string]func(string) (bool, error){
		"driver does not look": nil,
		"driver cannot look":   func(string) (bool, error) { return false, drivers.ErrLeftoverUnknown },
	} {
		t.Run(name, func(t *testing.T) {
			alloc := lostAlloc()
			alloc.Job.Type = structs.JobTypeBatch
			alloc.Job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 3, Interval: time.Hour,
				Interrupted: structs.RescheduleInterruptedFail}
			ar, m, conf := lostRunner(t, alloc, stop)
			go ar.Run()
			waitForEnd(t, ar)
			must.SliceEmpty(t, m.called("start"))
			state := ar.AllocState()
			must.Eq(t, structs.AllocClientStatusFailed, state.ClientStatus)
			text := restoreText(ar, "web")
			must.StrContains(t, text, "is not known")
			must.StrContains(t, text, alloc.ID)

			// The servers do interrupted work again only when the job allows it
			var told *structs.Allocation
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
				told = conf.StateUpdater.(*MockStateUpdater).Last()
				return told != nil && told.ClientStatus == structs.AllocClientStatusFailed
			}), wait.Timeout(10*time.Second), wait.Gap(5*time.Millisecond)))
			after := alloc.Copy()
			after.ClientStatus, after.TaskStates = told.ClientStatus, told.TaskStates
			must.True(t, after.Interrupted(alloc.Job))
			must.False(t, after.FailedForGood(alloc.Job))
			after.Job.TaskGroups[0].ReschedulePolicy.Interrupted = structs.RescheduleInterruptedRerun
			must.False(t, after.Interrupted(after.Job))
			must.True(t, after.ShouldReschedule(after.Job.TaskGroups[0].ReschedulePolicy, time.Now()))

			// It is the same after a restart of the client
			next := *conf
			next.StateLost = false
			restored, err := NewAllocRunner(&next)
			must.NoError(t, err)
			must.NoError(t, restored.Restore())
			must.Eq(t, structs.AllocClientStatusFailed, restored.AllocState().ClientStatus)
			go restored.Run()
			waitForEnd(t, restored.(*allocRunner))
			must.Eq(t, structs.AllocClientStatusFailed, restored.AllocState().ClientStatus)
			must.SliceEmpty(t, m.called("start"))
		})
	}
}

// The machine was started after the allocation: nothing of it is left, also when the driver
// cannot tell. What a driver can tell counts more.
func TestAllocRunner_StateLost_MachineStarted(t *testing.T) {
	ci.Parallel(t)
	const why = "the machine was started later"
	notSure := func(string) (bool, error) { return false, drivers.ErrLeftoverUnknown }
	for name, tc := range map[string]struct {
		stop     func(string) (bool, error)
		remote   bool // the driver runs its tasks on other machines
		stopped  bool // by the servers
		expected string
		event    string
	}{
		"driver does not look": {expected: structs.AllocClientStatusRunning, event: why + ". The task starts again"},
		"driver cannot look":   {stop: notSure, expected: structs.AllocClientStatusRunning, event: why + ". The task starts again"},
		"driver can tell": {stop: func(string) (bool, error) { return false, nil },
			expected: structs.AllocClientStatusRunning, event: "No process was left, and the task starts again"},
		"allocation is stopped": {stop: notSure, stopped: true, expected: structs.AllocClientStatusFailed,
			event: why + ". How the task ended is not known"},
		"driver runs tasks elsewhere": {remote: true, expected: structs.AllocClientStatusFailed, event: "is not known"},
		"a process of the task was there": {stop: func(string) (bool, error) { return true, drivers.ErrLeftoverUnknown },
			expected: structs.AllocClientStatusFailed, event: "is not known"},
		"another task still ran": {
			stop: func(task string) (bool, error) {
				if task == "side" {
					return true, nil
				}
				return false, drivers.ErrLeftoverUnknown
			},
			expected: structs.AllocClientStatusFailed, event: "is not known"},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			alloc := lostAlloc()
			tg := alloc.Job.TaskGroups[0]
			side := tg.Tasks[0].Copy()
			side.Name = "side"
			tg.Tasks = append(tg.Tasks, side)
			alloc.AllocatedResources.Tasks["side"] = alloc.AllocatedResources.Tasks["web"].Copy()
			alloc.TaskStates["side"] = alloc.TaskStates["web"].Copy()
			if tc.stopped {
				alloc.DesiredStatus = structs.AllocDesiredStatusStop
			}
			conf, cleanup := testAllocRunnerConfig(t, alloc)
			t.Cleanup(cleanup)
			m := &lookingDrivers{Manager: conf.DriverManager, stop: tc.stop,
				caps: func(caps *drivers.Capabilities) { caps.RemoteTasks = tc.remote }}
			conf.DriverManager, conf.StateDB = m, cstate.NewMemDB(conf.Logger)
			conf.StateLost, conf.EndedWithMachine = true, why
			runner, err := NewAllocRunner(conf)
			must.NoError(t, err)
			ar := runner.(*allocRunner)

			go ar.Run()
			if tc.expected == structs.AllocClientStatusRunning {
				WaitForClientState(t, ar, tc.expected)
				must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(m.called("start")) == 3 }),
					wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond)))
			} else {
				waitForEnd(t, ar)
				must.Eq(t, tc.expected, ar.AllocState().ClientStatus)
				must.SliceEmpty(t, m.called("start"))
			}
			must.StrContains(t, restoreText(ar, "web"), tc.event)
			ar.Destroy()
			<-ar.DestroyCh()
		})
	}
}

// The start of the machine says nothing of a process that is known and could not be stopped.
func TestAllocRunner_StateLost_MachineStarted_Errors(t *testing.T) {
	ci.Parallel(t)
	ar, _, _ := lostRunner(t, lostAlloc(), nil)
	ar.endedWithMachine = "the machine was started later"
	failed := map[string]error{"web": errors.New("no answer of the daemon")}
	ar.dropEnded(failed)
	must.MapLen(t, 1, failed)
	failed = map[string]error{"web": fmt.Errorf("driver: %w", drivers.ErrLeftoverUnknown)}
	ar.dropEnded(failed)
	must.MapEmpty(t, failed)
}

// One task that may still run keeps the others from a start too.
func TestAllocRunner_StateLost_OneTaskNotSure(t *testing.T) {
	ci.Parallel(t)
	alloc := lostAlloc()
	tg := alloc.Job.TaskGroups[0]
	side := tg.Tasks[0].Copy()
	side.Name = "side"
	tg.Tasks = append(tg.Tasks, side)
	alloc.AllocatedResources.Tasks["side"] = alloc.AllocatedResources.Tasks["web"].Copy()
	alloc.TaskStates["side"] = alloc.TaskStates["web"].Copy()
	ar, m, _ := lostRunner(t, alloc, func(task string) (bool, error) {
		if task == "side" {
			return false, drivers.ErrLeftoverUnknown
		}
		return true, nil
	})
	go ar.Run()
	waitForEnd(t, ar)
	must.SliceEmpty(t, m.called("start"))
	must.Eq(t, structs.AllocClientStatusFailed, ar.AllocState().ClientStatus)
	must.StrContains(t, restoreText(ar, "side"), "is not known")
	must.StrContains(t, restoreText(ar, "web"), `because of what may be left of task "side"`)
}

// The servers stopped the allocation while its client had no state of it. It is complete only
// when the client saw the end of the work.
func TestAllocRunner_StateLost_Stopped(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name     string
		found    bool
		err      error
		expected string
	}{
		{"stopped", true, nil, structs.AllocClientStatusComplete},
		{"none left", false, nil, structs.AllocClientStatusFailed},
		{"not sure", false, drivers.ErrLeftoverUnknown, structs.AllocClientStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alloc := lostAlloc()
			alloc.DesiredStatus = structs.AllocDesiredStatusStop
			ar, m, _ := lostRunner(t, alloc, func(string) (bool, error) { return tc.found, tc.err })
			go ar.Run()
			waitForEnd(t, ar)
			must.Eq(t, []string{"stop web"}, m.called(""))
			state := ar.AllocState()
			must.Eq(t, tc.expected, state.ClientStatus)
			test.Eq(t, structs.TaskStateDead, state.TaskStates["web"].State)
			test.Eq(t, tc.found, slices.ContainsFunc(state.TaskStates["web"].Events,
				func(e *structs.TaskEvent) bool { return e.Type == structs.TaskKilled }))
		})
	}
}

// The client ends while it stops what is left. The next one knows that the state is lost.
func TestAllocRunner_StateLost_Shutdown(t *testing.T) {
	ci.Parallel(t)
	alloc := lostAlloc()
	inStop := make(chan struct{})
	var once sync.Once
	ar, m, conf := lostRunner(t, alloc, func(string) (bool, error) {
		once.Do(func() { close(inStop) })
		time.Sleep(200 * time.Millisecond)
		return false, context.Canceled
	})
	go ar.Run()
	<-inStop
	ar.Shutdown()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		select {
		case <-ar.ShutdownCh():
			return true
		default:
			return false
		}
	}), wait.Timeout(20*time.Second), wait.Gap(10*time.Millisecond)))
	must.SliceEmpty(t, m.called("start"))
	state, _, err := conf.StateDB.GetTaskRunnerState(alloc.ID, "web")
	must.NoError(t, err)
	must.True(t, state == nil || state.StateLost)
}

// addTask adds a copy of the task "web" to the allocation, with the state that the servers have.
func addTask(alloc *structs.Allocation, name, hook string, state *structs.TaskState) *structs.Task {
	tg := alloc.Job.TaskGroups[0]
	task := tg.Tasks[0].Copy()
	task.Name = name
	if hook != "" {
		task.Lifecycle = &structs.TaskLifecycleConfig{Hook: hook}
	}
	tg.Tasks = append(tg.Tasks, task)
	alloc.AllocatedResources.Tasks[name] = alloc.AllocatedResources.Tasks["web"].Copy()
	alloc.TaskStates[name] = state
	return task
}

func waitForStarts(t *testing.T, m *lookingDrivers, expected ...string) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(m.called("start")) >= len(expected) }),
		wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond)), must.Func(func() string {
		return fmt.Sprintf("calls %v", m.called(""))
	}))
	must.Eq(t, expected, m.called("start"))
}

// What a prestart task made for the main task is gone with the directory of the allocation. It
// runs again when a main task is to start, and only then.
func TestAllocRunner_StateLost_DirectoryLost(t *testing.T) {
	ci.Parallel(t)
	begin := time.Now().Add(-time.Hour)
	ended := func() *structs.TaskState {
		return &structs.TaskState{State: structs.TaskStateDead, StartedAt: begin, FinishedAt: begin.Add(time.Second),
			Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskStarted), structs.NewTaskEvent(structs.TaskTerminated)}}
	}
	running := func() *structs.TaskState {
		return &structs.TaskState{State: structs.TaskStateRunning, StartedAt: begin,
			Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskStarted)}}
	}
	pending := func() *structs.TaskState { return &structs.TaskState{State: structs.TaskStatePending} }
	const poststart, poststop = structs.TaskLifecycleHookPoststart, structs.TaskLifecycleHookPoststop

	for name, tc := range map[string]struct {
		alloc  func(alloc *structs.Allocation)
		starts []string
		status string // the allocation ends with it; empty when it runs on
	}{
		"main task runs": {alloc: func(*structs.Allocation) {}, starts: []string{"start init", "start web"}},
		"one of two main tasks had ended": {starts: []string{"start init", "start web"}, alloc: func(alloc *structs.Allocation) {
			alloc.Job.Type = structs.JobTypeBatch
			addTask(alloc, "other", "", ended())
		}},
		"poststart task had ended": {starts: []string{"start init", "start web"}, alloc: func(alloc *structs.Allocation) {
			addTask(alloc, "after", poststart, ended())
		}},
		"poststart task had not started": {starts: []string{"start init", "start web", "start after"}, alloc: func(alloc *structs.Allocation) {
			addTask(alloc, "after", poststart, pending())
		}},
		"main task had ended, poststart task runs": {status: structs.AllocClientStatusComplete, starts: []string{"start after"},
			alloc: func(alloc *structs.Allocation) {
				alloc.Job.Type = structs.JobTypeBatch
				alloc.TaskStates["web"] = ended()
				addTask(alloc, "after", poststart, running()).Config = map[string]any{"run_for": "50ms"}
			}},
		"main task had ended, poststop task is left": {status: structs.AllocClientStatusComplete, starts: []string{"start stop"},
			alloc: func(alloc *structs.Allocation) {
				alloc.Job.Type = structs.JobTypeBatch
				alloc.TaskStates["web"] = ended()
				addTask(alloc, "stop", poststop, pending()).Config = map[string]any{"run_for": "50ms"}
			}},
		"leader had ended": {status: structs.AllocClientStatusComplete, starts: []string{}, alloc: func(alloc *structs.Allocation) {
			alloc.Job.Type = structs.JobTypeBatch
			addTask(alloc, "lead", "", ended()).Leader = true
		}},
		"prestart task had failed": {status: structs.AllocClientStatusFailed, starts: []string{}, alloc: func(alloc *structs.Allocation) {
			alloc.TaskStates["init"].Failed = true
		}},
		"prestart task fails now": {status: structs.AllocClientStatusFailed, starts: []string{"start init", "start init"},
			alloc: func(alloc *structs.Allocation) {
				task := alloc.Job.TaskGroups[0].LookupTask("init")
				task.Config = map[string]any{"run_for": "10ms", "exit_code": 1}
				task.RestartPolicy = &structs.RestartPolicy{Attempts: 1, Interval: time.Hour, Delay: time.Millisecond,
					Mode: structs.RestartPolicyModeFail}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			alloc := lostAlloc()
			tc.alloc(alloc)
			// Whether something is left is not known of the task that had ended, and that is enough
			ar, m, _ := lostRunner(t, alloc, func(task string) (bool, error) {
				if task == "init" {
					return false, drivers.ErrLeftoverUnknown
				}
				return true, nil
			})
			go ar.Run()
			again := slices.Contains(tc.starts, "start init")
			if tc.status != "" {
				waitForEnd(t, ar)
				must.Eq(t, tc.starts, m.called("start"))
				must.Eq(t, tc.status, ar.AllocState().ClientStatus)
				must.Eq(t, again, strings.Contains(restoreText(ar, "init"), "runs again"))
				return
			}
			waitForStarts(t, m, tc.starts...)
			state := ar.AllocState().TaskStates["init"]
			must.True(t, state.Successful())
			must.True(t, state.FinishedAt.After(state.StartedAt))
			must.Eq(t, again, strings.Contains(restoreText(ar, "init"), "runs again"))
			ar.Destroy()
			<-ar.DestroyCh()
		})
	}
}

// A sidecar works beside the main task, and is not one that prepares its files.
func TestAllocRunner_StateLost_DirectoryLost_Sidecar(t *testing.T) {
	ci.Parallel(t)
	for sidecar, expected := range map[bool]string{false: structs.TaskStatePending, true: structs.TaskStateDead} {
		alloc := lostAlloc()
		alloc.Job.TaskGroups[0].LookupTask("init").Lifecycle.Sidecar = sidecar
		ar, _, _ := lostRunner(t, alloc, nil)
		must.Eq(t, expected, ar.tasks["init"].TaskState().State)
		ar.abandon()
	}
}

// The restarts that were counted stay, and the restart policy begins again. An allocation of a
// deployment gets healthy after the main task has started, and never unhealthy.
func TestAllocRunner_StateLost_DirectoryLost_Health(t *testing.T) {
	ci.Parallel(t)
	alloc := lostAlloc()
	alloc.DeploymentID = "deployment"
	alloc.Job.TaskGroups[0].Update = &structs.UpdateStrategy{MaxParallel: 1, HealthCheck: structs.UpdateStrategyHealthCheck_TaskStates,
		MinHealthyTime: 10 * time.Millisecond, HealthyDeadline: time.Minute}
	alloc.TaskStates["init"].Restarts = 3
	alloc.Job.TaskGroups[0].LookupTask("init").Config = map[string]any{"run_for": "300ms"}
	ar, m, conf := lostRunner(t, alloc, func(string) (bool, error) { return true, nil })
	t.Cleanup(func() {
		ar.Destroy()
		<-ar.DestroyCh()
	})
	go ar.Run()
	updater := conf.StateUpdater.(*MockStateUpdater)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		last := updater.Last()
		return last != nil && last.DeploymentStatus.IsHealthy()
	}), wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond)))
	must.Eq(t, []string{"start init", "start web"}, m.called("start"))
	must.Eq(t, 3, ar.AllocState().TaskStates["init"].Restarts)

	updater.mu.Lock()
	defer updater.mu.Unlock()
	for _, update := range updater.Updates {
		must.False(t, update.DeploymentStatus.IsUnhealthy())
		must.False(t, update.ClientTerminalStatus())
		if update.DeploymentStatus.IsHealthy() {
			must.Eq(t, structs.TaskStateRunning, update.TaskStates["web"].State)
		}
	}
}

// pendingDB looks at what is stored when a task stops being one whose state is lost.
type pendingDB struct {
	cstate.StateDB
	t *testing.T
}

func (db *pendingDB) PutTaskRunnerLocalState(allocID, task string, local *trstate.LocalState) error {
	if !local.StateLost && !local.RunComplete {
		_, state, err := db.GetTaskRunnerState(allocID, task)
		test.NoError(db.t, err)
		test.NotNil(db.t, state, test.Sprintf("the client could end now, and the next one would not know what became of %s", task))
	}
	return db.StateDB.PutTaskRunnerLocalState(allocID, task, local)
}

// The client ends before the prestart task has run again. The next one, which has the state,
// goes on with it.
func TestAllocRunner_StateLost_DirectoryLost_ClientRestart(t *testing.T) {
	ci.Parallel(t)
	for _, inRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("while it runs %v", inRun), func(t *testing.T) {
			ci.Parallel(t)
			alloc := lostAlloc()
			if inRun {
				// The mock driver ends the run when the first client ends before the output is open
				task := alloc.Job.TaskGroups[0].LookupTask("init")
				task.Config = map[string]any{"run_for": "2s"}
				task.RestartPolicy = &structs.RestartPolicy{Attempts: 3, Interval: time.Hour, Delay: time.Millisecond,
					Mode: structs.RestartPolicyModeFail}
			}
			conf, cleanup := testAllocRunnerConfig(t, alloc)
			t.Cleanup(cleanup)
			m := &lookingDrivers{Manager: conf.DriverManager, stop: func(string) (bool, error) { return true, nil }}
			conf.DriverManager, conf.StateDB, conf.StateLost = m, &pendingDB{StateDB: cstate.NewMemDB(conf.Logger), t: t}, true
			must.NoError(t, conf.StateDB.PutAllocation(alloc))
			first, err := NewAllocRunner(conf)
			must.NoError(t, err)
			if inRun {
				go first.Run()
				waitForStarts(t, m, "start init")
				first.Shutdown()
				<-first.ShutdownCh()
			} else {
				must.True(t, first.(*allocRunner).stopLost())
				first.(*allocRunner).abandon()
			}

			next := *conf
			next.StateLost = false
			second, err := NewAllocRunner(&next)
			must.NoError(t, err)
			must.NoError(t, second.Restore())
			go second.Run()
			if inRun {
				must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return slices.Contains(m.called("start"), "start web") }),
					wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond)))
				must.Eq(t, "start web", m.called("start")[len(m.called("start"))-1])
			} else {
				waitForStarts(t, m, "start init", "start web")
			}
			must.True(t, second.AllocState().TaskStates["init"].Successful())
			second.Destroy()
			<-second.DestroyCh()
		})
	}
}
