// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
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
			must.Eq(t, tc.ended, state.EndedByItself())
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
