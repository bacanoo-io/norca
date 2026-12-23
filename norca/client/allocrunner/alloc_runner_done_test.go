// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// What the client reports of a batch allocation tells the servers whether it did its work
// or was stopped before. The task of the mock driver ends with exit code 0 when it is
// killed too.
func TestAllocRunner_ReportsWorkDone(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name, runFor string
		stop, done   bool
	}{
		{name: "finished", runFor: "10ms", done: true},
		{name: "stopped", runFor: "100s", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			alloc := mock.BatchAlloc()
			task := alloc.Job.TaskGroups[0].Tasks[0]
			task.Driver, task.KillTimeout = "mock_driver", 10*time.Millisecond
			task.Config = map[string]interface{}{"run_for": tc.runFor}
			conf, cleanup := testAllocRunnerConfig(t, alloc)
			t.Cleanup(cleanup)
			ar, err := NewAllocRunner(conf)
			must.NoError(t, err)
			t.Cleanup(func() { destroy(ar) })
			go ar.Run()
			waitFor := func(status string) *structs.Allocation {
				var last *structs.Allocation
				must.Wait(t, wait.InitialSuccess(wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond), wait.BoolFunc(func() bool {
					last = conf.StateUpdater.(*MockStateUpdater).Last()
					return last != nil && last.ClientStatus == status
				})))
				return last
			}

			if tc.stop {
				waitFor(structs.AllocClientStatusRunning)
				stopped := alloc.Copy()
				stopped.DesiredStatus = structs.AllocDesiredStatusStop
				ar.Update(stopped)
			}
			reported := alloc.Copy()
			reported.TaskStates = waitFor(structs.AllocClientStatusComplete).TaskStates
			must.Eq(t, tc.done, reported.RanSuccessfully())
		})
	}
}
