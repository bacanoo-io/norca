// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// Updates in place of an allocation whose prestart task has ended and whose sidecar failed for
// good leave the ended tasks alone, and the main task runs on.
func TestAllocRunner_UpdateInPlace_EndedTasks(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.LifecycleAlloc()
	alloc.Job.Type = structs.JobTypeService
	tg := alloc.Job.TaskGroups[0]
	policy := &structs.RestartPolicy{Attempts: 0, Interval: time.Minute, Mode: structs.RestartPolicyModeFail}
	tg.RestartPolicy = policy
	web, side, first := tg.Tasks[0], tg.Tasks[1], tg.Tasks[2]
	for _, task := range tg.Tasks {
		task.Config["run_for"] = "10ms"
		task.RestartPolicy = policy
		task.LogConfig = structs.DefaultLogConfig()
	}
	web.Config["run_for"] = "100s"
	side.Lifecycle = &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPoststart}
	first.Lifecycle = &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart}

	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	ar, err := NewAllocRunner(conf)
	must.NoError(t, err)
	defer destroy(ar)
	go ar.Run()
	ok := func() bool {
		states := ar.AllocState().TaskStates
		for _, task := range tg.Tasks {
			want := structs.TaskStateDead
			if task == web {
				want = structs.TaskStateRunning
			}
			if states[task.Name] == nil || states[task.Name].State != want {
				return false
			}
		}
		return true
	}
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(ok), wait.Timeout(20*time.Second), wait.Gap(10*time.Millisecond)))
	events := func() (n int) {
		for _, s := range ar.AllocState().TaskStates {
			n += len(s.Events)
		}
		return n
	}
	before := events()
	for i := range 50 {
		update := alloc.Copy()
		update.Job = alloc.Job.Copy()
		update.AllocModifyIndex += uint64(i + 1)
		for _, task := range update.Job.TaskGroups[0].Tasks {
			task.RestartPolicy = &structs.RestartPolicy{Attempts: 5, Interval: time.Hour, Delay: time.Millisecond, Mode: structs.RestartPolicyModeDelay}
			task.LogConfig.MaxFiles, task.KillTimeout = 1+i%5, time.Duration(i)
		}
		ar.Update(update)
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(time.Second)
	must.True(t, ok())
	must.Eq(t, before, events())
}
