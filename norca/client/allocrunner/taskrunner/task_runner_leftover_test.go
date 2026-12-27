// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// startDriver is the mock driver with a function that is called for each start.
type startDriver struct {
	drivers.DriverPlugin
	start  func(cfg *drivers.TaskConfig) error
	starts atomic.Int32
}

func (d *startDriver) StartTask(cfg *drivers.TaskConfig) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	d.starts.Add(1)
	if d.start != nil {
		if err := d.start(cfg); err != nil {
			return nil, nil, err
		}
	}
	return d.DriverPlugin.StartTask(cfg)
}

// leftoverDriver is one that can look for what an interrupted start has left.
type leftoverDriver struct {
	*startDriver
	stop func(ctx context.Context, start *drivers.TaskStart, timeout time.Duration, signal string) (bool, error)

	mu    sync.Mutex
	stops []*drivers.TaskStart
}

func (d *leftoverDriver) StopLeftover(ctx context.Context, start *drivers.TaskStart, timeout time.Duration, signal string) (bool, error) {
	d.mu.Lock()
	d.stops = append(d.stops, start)
	d.mu.Unlock()
	return d.stop(ctx, start, timeout, signal)
}

func (d *leftoverDriver) stopped() []*drivers.TaskStart {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.stops)
}

// startTestAlloc returns an allocation with a task that runs until it is killed.
func startTestAlloc() *structs.Allocation {
	alloc := mock.Alloc()
	tg := alloc.Job.TaskGroups[0]
	tg.RestartPolicy = &structs.RestartPolicy{Attempts: 3, Interval: time.Hour, Delay: time.Millisecond, Mode: structs.RestartPolicyModeFail}
	task := tg.Tasks[0]
	task.RestartPolicy = tg.RestartPolicy
	task.Driver, task.Config = "mock_driver", map[string]any{"run_for": "1h"}
	task.Services, tg.Services = nil, nil
	task.KillTimeout, task.KillSignal = 3*time.Second, "SIGUSR1"
	return alloc
}

func localState(t *testing.T, db cstate.StateDB, alloc *structs.Allocation) *state.LocalState {
	t.Helper()
	ls, _, err := db.GetTaskRunnerState(alloc.ID, alloc.Job.TaskGroups[0].Tasks[0].Name)
	must.NoError(t, err)
	return ls.Copy()
}

// interruptedStart runs a task whose driver does not return from the start, and returns the
// configuration of a client that was started after this one was killed: it has the state that was
// on disk then.
func interruptedStart(t *testing.T, alloc *structs.Allocation) (*Config, string) {
	t.Helper()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
	t.Cleanup(cleanup)
	db := cstate.NewMemDB(conf.Logger)
	conf.StateDB = db

	first, err := NewTaskRunner(conf)
	must.NoError(t, err)
	inStart, release := make(chan string, 1), make(chan struct{})
	first.driver = &startDriver{DriverPlugin: first.driver, start: func(cfg *drivers.TaskConfig) error {
		inStart <- cfg.ID
		<-release
		return errors.New("killed")
	}}
	go first.Run()
	var id string
	select {
	case id = <-inStart:
	case <-time.After(20 * time.Second):
		t.Fatal("the task did not start")
	}

	ls, ts, err := db.GetTaskRunnerState(alloc.ID, task.Name)
	must.NoError(t, err)
	disk := cstate.NewMemDB(conf.Logger)
	must.NoError(t, disk.PutTaskRunnerLocalState(alloc.ID, task.Name, ls))
	must.NoError(t, disk.PutTaskState(alloc.ID, task.Name, ts))
	t.Cleanup(func() {
		first.killCtxCancel()
		close(release)
		<-first.WaitCh()
	})

	next := *conf
	next.StateDB = disk
	return &next, id
}

// restarted returns the restored runner of the task, with a driver that can stop what was left.
func restarted(t *testing.T, conf *Config, stop func(ctx context.Context, start *drivers.TaskStart, timeout time.Duration, signal string) (bool, error)) (*TaskRunner, *leftoverDriver) {
	t.Helper()
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	d := &leftoverDriver{startDriver: &startDriver{DriverPlugin: tr.driver}, stop: stop}
	tr.driver = d
	tr.leftoverBackoff = time.Millisecond
	must.NoError(t, tr.Restore())
	t.Cleanup(func() { _ = tr.Kill(context.Background(), nil) })
	return tr, d
}

func messagesOf(tr *TaskRunner, eventType string) []string {
	var messages []string
	for _, event := range tr.TaskState().Events {
		if event.Type == eventType {
			messages = append(messages, event.DisplayMessage)
		}
	}
	return messages
}

func waitForState(t *testing.T, tr *TaskRunner, expected string) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return tr.TaskState().State == expected }),
		wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond)))
}

func waitForEnd(t *testing.T, tr *TaskRunner) {
	t.Helper()
	select {
	case <-tr.WaitCh():
	case <-time.After(20 * time.Second):
		t.Fatal("the runner did not end")
	}
}

// The state on disk tells of the start before the driver has begun it, and of the handle once
// there is one.
func TestTaskRunner_StartIsSavedBeforeTheDriver(t *testing.T) {
	ci.Parallel(t)
	alloc := startTestAlloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
	defer cleanup()
	conf.StateDB = cstate.NewMemDB(conf.Logger)
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)

	var lock sync.Mutex // the driver starts the task again below
	var saved []*state.LocalState
	var starts []*drivers.TaskStart
	tr.driver = &startDriver{DriverPlugin: tr.driver, start: func(cfg *drivers.TaskConfig) error {
		lock.Lock()
		defer lock.Unlock()
		saved = append(saved, localState(t, conf.StateDB, alloc))
		starts = append(starts, drivers.NewTaskStart(cfg))
		if len(starts) == 1 {
			return structs.NewRecoverableError(errors.New("not yet"), true)
		}
		return nil
	}}
	go tr.Run()
	defer func() { _ = tr.Kill(context.Background(), nil) }()
	waitForState(t, tr, structs.TaskStateRunning)

	must.Len(t, 2, saved)
	for i, ls := range saved {
		must.Eq(t, starts[i], ls.PendingStart)
		must.Nil(t, ls.TaskHandle)
	}
	must.NotEq(t, starts[0].ID, starts[1].ID)
	must.Eq(t, conf.TaskDir.Dir, starts[0].TaskDir)
	ls := localState(t, conf.StateDB, alloc)
	must.Nil(t, ls.PendingStart)
	second := starts[1].ID
	must.Eq(t, second, ls.TaskHandle.Config.ID)

	// The next run of the task: the handle of the one before is no longer valid
	must.NoError(t, tr.Restart(context.Background(), structs.NewTaskEvent(structs.TaskRestartSignal), false))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		ls := localState(t, conf.StateDB, alloc)
		return ls.TaskHandle != nil && ls.TaskHandle.Config.ID != second
	}), wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond)))
	lock.Lock()
	defer lock.Unlock()
	must.Len(t, 3, saved)
	must.Nil(t, saved[2].TaskHandle)
	must.Eq(t, starts[2], saved[2].PendingStart)
}

// A start that fails leaves no note: the driver has cleaned up after itself.
func TestTaskRunner_FailedStartIsNotPending(t *testing.T) {
	ci.Parallel(t)
	alloc := startTestAlloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
	defer cleanup()
	conf.StateDB = cstate.NewMemDB(conf.Logger)
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	tr.driver = &startDriver{DriverPlugin: tr.driver, start: func(*drivers.TaskConfig) error { return errors.New("no such image") }}
	go tr.Run()
	defer func() { _ = tr.Kill(context.Background(), nil) }()
	waitForState(t, tr, structs.TaskStateDead)
	must.Nil(t, localState(t, conf.StateDB, alloc).PendingStart)
}

// The restarted client stops what the interrupted start has left, and starts the task after that.
func TestTaskRunner_InterruptedStart(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name    string
		answers []error // of the attempts to stop the leftover
		found   bool
		message string
	}{
		{name: "left", found: true, message: "is stopped", answers: []error{nil}},
		{name: "nothing left", message: "No process was left", answers: []error{nil}},
		{name: "stopped at the third attempt", found: true, message: "is stopped", answers: []error{errors.New("busy"), errors.New("busy"), nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			alloc := startTestAlloc()
			conf, id := interruptedStart(t, alloc)

			var d *leftoverDriver
			var tr *TaskRunner
			tr, d = restarted(t, conf, func(_ context.Context, start *drivers.TaskStart, timeout time.Duration, signal string) (bool, error) {
				test.Zero(t, d.starts.Load(), test.Sprint("started beside what was left"))
				test.Eq(t, id, start.ID)
				test.Eq(t, alloc.ID, start.AllocID)
				test.Eq(t, conf.TaskDir.Dir, start.TaskDir)
				test.Eq(t, 3*time.Second, timeout)
				test.Eq(t, "SIGUSR1", signal)
				test.NotNil(t, localState(t, conf.StateDB, alloc).PendingStart, test.Sprint("forgotten before it is stopped"))
				return tc.found, tc.answers[len(d.stopped())-1]
			})
			go tr.Run()
			waitForState(t, tr, structs.TaskStateRunning)

			must.Len(t, len(tc.answers), d.stopped())
			must.Eq(t, 1, d.starts.Load())
			ls := localState(t, conf.StateDB, alloc)
			must.Nil(t, ls.PendingStart)
			must.NotNil(t, ls.TaskHandle)

			messages := messagesOf(tr, structs.TaskStartInterrupted)
			must.StrContains(t, messages[len(messages)-1], tc.message)
			if len(tc.answers) > 1 {
				must.Len(t, 2, messages) // the first failure and the end, not each failure
				must.StrContains(t, messages[0], "busy")
			}
			must.Zero(t, tr.TaskState().Restarts)
			must.SliceEmpty(t, messagesOf(tr, structs.TaskRestarting))
		})
	}
}

// Drivers that cannot look for a leftover, such as external plugins, start the task as before.
func TestTaskRunner_InterruptedStart_DriverCannotLook(t *testing.T) {
	ci.Parallel(t)
	alloc := startTestAlloc()
	conf, _ := interruptedStart(t, alloc)
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	d := &startDriver{DriverPlugin: tr.driver}
	tr.driver = d
	must.NoError(t, tr.Restore())
	go tr.Run()
	defer func() { _ = tr.Kill(context.Background(), nil) }()
	waitForState(t, tr, structs.TaskStateRunning)

	must.Eq(t, 1, d.starts.Load())
	messages := messagesOf(tr, structs.TaskStartInterrupted)
	must.Len(t, 1, messages)
	must.StrContains(t, messages[0], "cannot look")
	must.Nil(t, localState(t, conf.StateDB, alloc).PendingStart)
}

// A leftover that cannot be stopped is not joined by a second process: the task fails, and the
// next start of the client tries once more.
func TestTaskRunner_InterruptedStart_CannotStop(t *testing.T) {
	ci.Parallel(t)
	alloc := startTestAlloc()
	conf, id := interruptedStart(t, alloc)
	tr, d := restarted(t, conf, func(context.Context, *drivers.TaskStart, time.Duration, string) (bool, error) {
		return true, errors.New("not permitted")
	})
	go tr.Run()
	waitForEnd(t, tr)

	must.Zero(t, d.starts.Load())
	must.Len(t, killFailureLimit, d.stopped())
	must.Eq(t, structs.TaskStateDead, tr.TaskState().State)
	must.True(t, tr.TaskState().Failed)
	must.Eq(t, id, localState(t, conf.StateDB, alloc).PendingStart.ID)

	events := len(tr.TaskState().Events)
	tr, d = restarted(t, conf, func(context.Context, *drivers.TaskStart, time.Duration, string) (bool, error) {
		return true, nil
	})
	go tr.Run()
	waitForEnd(t, tr)
	must.Len(t, 1, d.stopped())
	must.Zero(t, d.starts.Load())
	must.Nil(t, localState(t, conf.StateDB, alloc).PendingStart)
	must.Len(t, events, tr.TaskState().Events)
}

// What is left is stopped also when the task is not to run any more.
func TestTaskRunner_InterruptedStart_NotToRun(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(t *testing.T, conf *Config){
		"killed before the client ended": func(t *testing.T, conf *Config) {
			ls := localState(t, conf.StateDB, conf.Alloc)
			ls.KillAsked = true
			must.NoError(t, conf.StateDB.PutTaskRunnerLocalState(conf.Alloc.ID, conf.Task.Name, ls))
		},
		"stopped while the client was away": func(_ *testing.T, conf *Config) {
			conf.Alloc = conf.Alloc.Copy()
			conf.Alloc.DesiredStatus = structs.AllocDesiredStatusStop
		},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			alloc := startTestAlloc()
			conf, _ := interruptedStart(t, alloc)
			change(t, conf)
			tr, d := restarted(t, conf, func(context.Context, *drivers.TaskStart, time.Duration, string) (bool, error) {
				return true, nil
			})
			go tr.Run()
			waitForState(t, tr, structs.TaskStateDead)
			must.Len(t, 1, d.stopped())
			must.Zero(t, d.starts.Load())
			must.Nil(t, localState(t, conf.StateDB, alloc).PendingStart)
		})
	}
}

// A client that ends again in the middle of it leaves the note for the next one.
func TestTaskRunner_InterruptedStart_ShutdownInBetween(t *testing.T) {
	ci.Parallel(t)
	alloc := startTestAlloc()
	conf, id := interruptedStart(t, alloc)
	stopping := make(chan struct{})
	tr, d := restarted(t, conf, func(ctx context.Context, _ *drivers.TaskStart, _ time.Duration, _ string) (bool, error) {
		close(stopping)
		<-ctx.Done()
		return true, ctx.Err()
	})
	go tr.Run()
	select {
	case <-stopping:
	case <-time.After(20 * time.Second):
		t.Fatal("nobody asked the driver to stop what was left")
	}
	tr.Shutdown()
	must.Zero(t, d.starts.Load())
	must.Eq(t, id, localState(t, conf.StateDB, alloc).PendingStart.ID)
	must.Eq(t, structs.TaskStatePending, tr.TaskState().State)

	tr, d = restarted(t, conf, func(context.Context, *drivers.TaskStart, time.Duration, string) (bool, error) {
		return true, nil
	})
	go tr.Run()
	waitForState(t, tr, structs.TaskStateRunning)
	must.Len(t, 1, d.stopped())
	must.Eq(t, 1, d.starts.Load())
}

// fullDB fails the writes that tell of a start.
type fullDB struct {
	cstate.StateDB
	full atomic.Bool
}

func (db *fullDB) PutTaskRunnerLocalState(allocID, task string, ls *state.LocalState) error {
	if ls.PendingStart != nil && db.full.Load() {
		return errors.New("no space left on device")
	}
	return db.StateDB.PutTaskRunnerLocalState(allocID, task, ls)
}

// When the start cannot be saved the driver starts nothing, and the restart policy decides.
func TestTaskRunner_StartCannotBeSaved(t *testing.T) {
	ci.Parallel(t)
	alloc := startTestAlloc()
	alloc.Job.TaskGroups[0].RestartPolicy.Delay = 200 * time.Millisecond
	task := alloc.Job.TaskGroups[0].Tasks[0]
	conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
	defer cleanup()
	db := &fullDB{StateDB: cstate.NewMemDB(conf.Logger)}
	db.full.Store(true)
	conf.StateDB = db
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	d := &startDriver{DriverPlugin: tr.driver}
	tr.driver = d
	go tr.Run()
	defer func() { _ = tr.Kill(context.Background(), nil) }()

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return tr.TaskState().Restarts > 0 }),
		wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond)))
	must.Zero(t, d.starts.Load())
	must.True(t, slices.ContainsFunc(messagesOf(tr, structs.TaskSetupFailure), func(m string) bool {
		return strings.Contains(m, "no space left on device")
	}))

	db.full.Store(false)
	waitForState(t, tr, structs.TaskStateRunning)
	must.Eq(t, 1, d.starts.Load())
}
