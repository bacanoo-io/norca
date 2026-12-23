// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

var _ interfaces.TaskUpdateHook = (*logmonHook)(nil)

// stopRecorder is a driver that records how its tasks are stopped.
type stopRecorder struct {
	drivers.DriverPlugin
	stops chan string
}

func (d *stopRecorder) StopTask(id string, timeout time.Duration, signal string) error {
	select {
	case d.stops <- fmt.Sprintf("%s within %v", signal, timeout):
	default: // the cleanup
	}
	return d.DriverPlugin.StopTask(id, timeout, signal)
}

// updateInPlaceAlloc returns an allocation of one task that the mock driver runs, and whose
// failure ends it.
func updateInPlaceAlloc(config map[string]any) *structs.Allocation {
	alloc := mock.Alloc()
	tg := alloc.Job.TaskGroups[0]
	tg.RestartPolicy = &structs.RestartPolicy{Attempts: 0, Interval: time.Minute, Mode: structs.RestartPolicyModeFail}
	task := tg.Tasks[0]
	task.Driver, task.Config = "mock_driver", config
	task.RestartPolicy, task.Services = nil, nil
	return alloc
}

// eachWay runs a test of an update in place twice: the task gets the update while it runs, and
// the task finds it when its client comes back, which was down meanwhile.
func eachWay(t *testing.T, alloc *structs.Allocation, change func(*structs.TaskGroup, *structs.Task),
	prepare func(*Config), check func(*testing.T, *TaskRunner, *stopRecorder)) {
	runner := func(t *testing.T, conf *Config) (*TaskRunner, *stopRecorder) {
		tr, err := NewTaskRunner(conf)
		must.NoError(t, err)
		recorder := &stopRecorder{DriverPlugin: tr.driver, stops: make(chan string, 1)}
		tr.driver = recorder
		return tr, recorder
	}
	setup := func(t *testing.T) (*Config, *structs.Allocation) {
		alloc := alloc.Copy()
		conf, cleanup := testTaskRunnerConfig(t, alloc, alloc.Job.TaskGroups[0].Tasks[0].Name)
		t.Cleanup(cleanup)
		conf.StateDB = cstate.NewMemDB(conf.Logger)
		if prepare != nil {
			prepare(conf)
		}
		update := alloc.Copy()
		update.Job = alloc.Job.Copy()
		update.Job.Version++
		change(update.Job.TaskGroups[0], update.Job.TaskGroups[0].Tasks[0])
		return conf, update
	}
	end := func(tr *TaskRunner) { _ = tr.Kill(context.Background(), structs.NewTaskEvent("cleanup")) }

	t.Run("while it runs", func(t *testing.T) {
		conf, update := setup(t)
		tr, recorder := runner(t, conf)
		go tr.Run()
		defer end(tr)
		testWaitForTaskToStart(t, tr)
		tr.Update(update)
		check(t, tr, recorder)
	})
	t.Run("client restarted", func(t *testing.T) {
		conf, update := setup(t)
		before, _ := runner(t, conf)
		go before.Run()
		testWaitForTaskToStart(t, before)
		before.Shutdown()

		conf.Alloc, conf.Task = update, update.Job.TaskGroups[0].Tasks[0]
		tr, recorder := runner(t, conf)
		must.NoError(t, tr.Restore())
		go tr.Run()
		defer end(tr)
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return tr.getDriverHandle() != nil }),
			wait.Timeout(10*time.Second), wait.Gap(5*time.Millisecond)))
		check(t, tr, recorder)
	})
}

// A new kill_timeout, kill_signal and shutdown_delay count for the end of the task that runs.
func TestTaskRunner_UpdateInPlace_Kill(t *testing.T) {
	ci.Parallel(t)
	alloc := updateInPlaceAlloc(map[string]any{"run_for": "100s"})
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.KillTimeout, task.KillSignal, task.ShutdownDelay = time.Second, "SIGINT", 0

	eachWay(t, alloc, func(_ *structs.TaskGroup, task *structs.Task) {
		task.KillTimeout, task.KillSignal, task.ShutdownDelay = 20*time.Second, "SIGTERM", time.Millisecond
	}, nil, func(t *testing.T, tr *TaskRunner, recorder *stopRecorder) {
		must.NoError(t, tr.Kill(context.Background(), structs.NewTaskEvent(structs.TaskKilling)))
		must.Eq(t, "SIGTERM within 20s", <-recorder.stops)
		must.True(t, slices.ContainsFunc(tr.TaskState().Events, func(event *structs.TaskEvent) bool {
			return event.Type == structs.TaskWaitingShuttingDownDelay
		}), must.Sprint("the task ended without the shutdown_delay"))
	})
}

// missingTask is a driver that knows no task.
type missingTask struct{ drivers.DriverPlugin }

func (missingTask) StopTask(string, time.Duration, string) error { return drivers.ErrTaskNotFound }

// The new kill_timeout is limited by the client like the first one, and the signal that leaves
// a remote task running comes before that of the job.
func TestDriverHandle_Kill(t *testing.T) {
	ci.Parallel(t)
	task := &structs.Task{KillTimeout: time.Second, KillSignal: "SIGINT"}
	recorder := &stopRecorder{DriverPlugin: missingTask{}, stops: make(chan string, 1)}
	handle := NewDriverHandle(recorder, "id", func() *structs.Task { return task }, 30*time.Second, nil)

	must.ErrorIs(t, handle.Kill(), drivers.ErrTaskNotFound)
	must.Eq(t, "SIGINT within 1s", <-recorder.stops)

	task = &structs.Task{KillTimeout: time.Hour, KillSignal: "SIGTERM"}
	must.ErrorIs(t, handle.Kill(), drivers.ErrTaskNotFound)
	must.Eq(t, "SIGTERM within 30s", <-recorder.stops)

	handle.SetKillSignal(drivers.DetachSignal)
	must.ErrorIs(t, handle.Kill(), drivers.ErrTaskNotFound)
	must.Eq(t, drivers.DetachSignal+" within 30s", <-recorder.stops)
}

// The next failure of the task that runs is judged by the new restart policy, whether it is
// that of the task or that of its group.
func TestTaskRunner_UpdateInPlace_RestartPolicy(t *testing.T) {
	ci.Parallel(t)
	policy := &structs.RestartPolicy{Attempts: 1, Interval: time.Minute, Delay: time.Millisecond, Mode: structs.RestartPolicyModeFail}
	for name, change := range map[string]func(*structs.TaskGroup, *structs.Task){
		"of the task":  func(_ *structs.TaskGroup, task *structs.Task) { task.RestartPolicy = policy },
		"of the group": func(tg *structs.TaskGroup, _ *structs.Task) { tg.RestartPolicy = policy },
	} {
		t.Run(name, func(t *testing.T) {
			alloc := updateInPlaceAlloc(map[string]any{"run_for": "2s", "exit_code": 1})
			eachWay(t, alloc, change, nil, func(t *testing.T, tr *TaskRunner, _ *stopRecorder) {
				testWaitForTaskToDie(t, tr)
				must.Eq(t, uint64(1), tr.TaskState().Restarts)
			})
		})
	}
}

// New sizes of the logs block count for the task that runs: files above the new number go.
func TestTaskRunner_UpdateInPlace_LogSizes(t *testing.T) {
	ci.Parallel(t)
	alloc := updateInPlaceAlloc(map[string]any{"run_for": "100s"})
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.LogConfig = &structs.LogConfig{MaxFiles: 10, MaxFileSizeMB: 10}
	var logs string

	eachWay(t, alloc, func(_ *structs.TaskGroup, task *structs.Task) {
		task.LogConfig = &structs.LogConfig{MaxFiles: 2, MaxFileSizeMB: 1}
	}, func(conf *Config) {
		logs = filepath.Join(conf.TaskDir.LogDir, task.Name+".stdout.")
		for i := range 5 {
			must.NoError(t, os.WriteFile(fmt.Sprint(logs, i), []byte("text"), 0o644))
		}
	}, func(t *testing.T, _ *TaskRunner, _ *stopRecorder) {
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			files, err := filepath.Glob(logs + "*")
			if err == nil && len(files) != 2 {
				err = fmt.Errorf("the files are %v", files)
			}
			return err
		}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	})
}
