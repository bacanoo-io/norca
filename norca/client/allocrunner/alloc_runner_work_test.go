// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// What the servers read of the work from the report of a client whose tasks ended in one way or
// another. The report has no job and no group: the servers have them.
func TestAllocRunner_HowTheWorkEnded(t *testing.T) {
	ci.Parallel(t)
	poststop := mock.LifecycleTaskDef{Name: "poststop", RunFor: "10ms", ExitCode: 1, Hook: "poststop"}
	for name, tc := range map[string]struct {
		tasks       []mock.LifecycleTaskDef
		stop        bool
		interrupted bool
	}{
		"stopped, and the poststop task fails":       {[]mock.LifecycleTaskDef{{Name: "main", RunFor: "100s"}, poststop}, true, true},
		"the main task fails, and the poststop task": {[]mock.LifecycleTaskDef{{Name: "main", RunFor: "10ms", ExitCode: 1}, poststop}, false, false},
		"a sidecar fails, and the main task is killed for it": {[]mock.LifecycleTaskDef{{Name: "main", RunFor: "100s"},
			{Name: "side", RunFor: "500ms", ExitCode: 1, Hook: "prestart", IsSidecar: true}, poststop}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			alloc := mock.LifecycleAllocFromTasks(tc.tasks)
			alloc.Job.Type = structs.JobTypeBatch
			group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
			group.ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 1, Interval: time.Hour, Interrupted: structs.RescheduleInterruptedFail}
			group.RestartPolicy = &structs.RestartPolicy{Mode: structs.RestartPolicyModeFail}
			for _, task := range group.Tasks {
				task.RestartPolicy = group.RestartPolicy
			}
			conf, cleanup := testAllocRunnerConfig(t, alloc)
			defer cleanup()
			ar, err := NewAllocRunner(conf)
			must.NoError(t, err)
			defer destroy(ar)
			go ar.Run()
			upd := conf.StateUpdater.(*MockStateUpdater)
			wait := func(what string, reached func(*structs.Allocation) bool) {
				t.Helper()
				testutil.WaitForResult(func() (bool, error) { last := upd.Last(); return last != nil && reached(last), nil },
					func(error) { t.Fatalf("not %s", what) })
			}
			if tc.stop {
				wait("running", func(a *structs.Allocation) bool { return a.ClientStatus == structs.AllocClientStatusRunning })
				stopped := alloc.Copy()
				stopped.DesiredStatus = structs.AllocDesiredStatusStop
				ar.Update(stopped)
			}
			wait("ended", func(a *structs.Allocation) bool {
				return a.ClientTerminalStatus() && a.TaskStates["poststop"].State == structs.TaskStateDead
			})
			last := upd.Last()
			stored := alloc.Copy()
			stored.DesiredStatus = structs.AllocDesiredStatusStop
			stored.ClientStatus, stored.TaskStates = last.ClientStatus, last.TaskStates
			must.Eq(t, structs.AllocClientStatusFailed, stored.ClientStatus)
			must.Eq(t, tc.interrupted, stored.Interrupted(stored.Job))
			must.Eq(t, !tc.interrupted, stored.StoppedStillDue(stored.Job))
			stored.DesiredStatus = structs.AllocDesiredStatusRun
			must.Eq(t, tc.interrupted, stored.StoppedByClient())
		})
	}
}
