// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The client restarts while a task is running or being killed. A task that was to be
// killed is killed after the restart, does not run again, and does not look like one that
// ended by itself, though it answers the kill with exit code 0. One whose kill nobody
// asked for runs to its end.
func TestTaskRunner_Restore_Killed(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		kill    bool // a kill was asked for before the restart
		stopped bool // the servers stopped the allocation
		gone    bool // the task ended while the client was away
		runFor  string
		ended   bool // the task ended by itself
	}{
		"no kill":                          {runFor: "2s", ended: true},
		"killed with its allocation":       {kill: true, stopped: true, runFor: "60s"},
		"killed alone":                     {kill: true, runFor: "60s"},
		"killed and gone":                  {kill: true, gone: true, runFor: "60s"},
		"stopped, kill not asked for yet":  {stopped: true, runFor: "60s"},
		"killed with its allocation, gone": {kill: true, stopped: true, gone: true, runFor: "60s"},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			alloc := mock.BatchAlloc()
			task := alloc.Job.TaskGroups[0].Tasks[0]
			task.Driver, task.KillTimeout = "mock_driver", 10*time.Millisecond
			task.Config = map[string]interface{}{"run_for": tc.runFor}
			conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
			t.Cleanup(cleanup)
			db, err := cstate.NewBoltStateDB(conf.Logger, t.TempDir())
			must.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			conf.StateDB = db

			before, err := NewTaskRunner(conf)
			must.NoError(t, err)
			go before.Run()
			testWaitForTaskToStart(t, before)
			taskID := before.getDriverHandle().ID()
			before.Shutdown()
			if tc.kill {
				// the client got no further than to ask for it
				must.NoError(t, before.Kill(context.Background(), structs.NewTaskEvent(structs.TaskKilling)))
			}
			if tc.gone {
				must.NoError(t, before.driver.DestroyTask(taskID, true))
			}

			if tc.stopped {
				conf.Alloc = alloc.Copy()
				conf.Alloc.DesiredStatus = structs.AllocDesiredStatusStop
			}
			after, err := NewTaskRunner(conf)
			must.NoError(t, err)
			must.NoError(t, after.Restore())
			go after.Run()
			t.Cleanup(func() { _ = after.Kill(context.Background(), nil) })
			testWaitForTaskToDie(t, after)

			state := after.TaskState()
			must.False(t, state.Failed)
			must.Eq(t, tc.ended, state.EndedByItself(false))
			if !tc.gone {
				must.True(t, state.EndedByItself(true), must.Sprint("the task answers with exit code 0"))
			}
			var started, killed int
			for _, event := range state.Events {
				switch event.Type {
				case structs.TaskStarted:
					started++
				case structs.TaskKilled:
					killed++
				}
			}
			must.Eq(t, 1, started)
			must.Eq(t, !tc.ended, killed == 1)
		})
	}
}

// The driver reports exit code 0 with an error: it could not learn how the task ended. The task
// has failed when it ended by itself. When it was killed it has not, but its work does not
// count as done either, also not with kill_exit_done.
func TestTaskRunner_ExitNotKnown(t *testing.T) {
	ci.Parallel(t)
	for _, kill := range []bool{false, true} {
		t.Run(fmt.Sprintf("killed %v", kill), func(t *testing.T) {
			ci.Parallel(t)
			alloc := mock.BatchAlloc()
			group := alloc.Job.TaskGroups[0]
			group.RestartPolicy = &structs.RestartPolicy{Mode: structs.RestartPolicyModeFail}
			task := group.Tasks[0]
			task.Driver, task.KillTimeout, task.RestartPolicy = "mock_driver", 10*time.Millisecond, group.RestartPolicy
			task.Config = map[string]interface{}{"run_for": "10ms", "exit_err_msg": "connection to the driver lost"}
			if kill {
				task.Config["run_for"] = "60s"
			}
			conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
			t.Cleanup(cleanup)
			tr, err := NewTaskRunner(conf)
			must.NoError(t, err)
			go tr.Run()
			t.Cleanup(func() { _ = tr.Kill(context.Background(), nil) })
			if kill {
				testWaitForTaskToStart(t, tr)
				_ = tr.Kill(context.Background(), structs.NewTaskEvent(structs.TaskKilling))
			}
			testWaitForTaskToDie(t, tr)

			state := tr.TaskState()
			must.Eq(t, !kill, state.Failed)
			must.False(t, state.EndedByItself(false))
			must.False(t, state.EndedByItself(true))
		})
	}
}

// The client restarts while it stops a task to restart it. The task runs again after the
// client is back, though it answered the signal with exit code 0, and it does so once.
func TestTaskRunner_Restore_Restarting(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		restart, kill bool // what was asked for before the client restarted
		gone          bool // the task ended while the client was away
		started       int
	}{
		"no restart":           {started: 1},
		"restart":              {restart: true, started: 2},
		"restart, gone":        {restart: true, gone: true, started: 2},
		"restart, then a kill": {restart: true, kill: true, started: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			alloc := mock.BatchAlloc()
			task := alloc.Job.TaskGroups[0].Tasks[0]
			task.Driver, task.KillTimeout = "mock_driver", 10*time.Millisecond
			task.Config = map[string]interface{}{"run_for": "3s"}
			conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
			t.Cleanup(cleanup)
			db, err := cstate.NewBoltStateDB(conf.Logger, t.TempDir())
			must.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			conf.StateDB = db

			before, err := NewTaskRunner(conf)
			must.NoError(t, err)
			go before.Run()
			testWaitForTaskToStart(t, before)
			taskID := before.getDriverHandle().ID()
			before.Shutdown()
			// the client got no further than to ask for it
			if tc.restart {
				before.storeRestartAsked(true)
			}
			if tc.kill {
				must.NoError(t, before.Kill(context.Background(), structs.NewTaskEvent(structs.TaskKilling)))
			}
			if tc.gone {
				must.NoError(t, before.driver.DestroyTask(taskID, true))
			}

			after, err := NewTaskRunner(conf)
			must.NoError(t, err)
			must.NoError(t, after.Restore())
			if after.waitOnServers {
				after.serversContactedCh = closedCh()
			}
			go after.Run()
			t.Cleanup(func() { _ = after.Kill(context.Background(), nil) })
			testWaitForTaskToDie(t, after)

			state := after.TaskState()
			must.False(t, state.Failed)
			must.Eq(t, !tc.kill, state.EndedByItself(false))
			started := 0
			for _, event := range state.Events {
				if event.Type == structs.TaskStarted {
					started++
				}
			}
			must.Eq(t, tc.started, started)
			after.stateLock.RLock()
			defer after.stateLock.RUnlock()
			must.False(t, after.localState.RestartAsked)
		})
	}
}

func closedCh() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
