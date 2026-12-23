// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func changed(alloc *structs.Allocation, change func(*structs.TaskGroup, *structs.Task)) *structs.Allocation {
	update := alloc.Copy()
	update.Job = alloc.Job.Copy()
	update.Job.Version++
	tg := update.Job.TaskGroups[0]
	change(tg, tg.Tasks[0])
	return update
}

// Many updates arrive while the task fails and starts again all the time, from the update
// hook as well as from restarts of a user. The last one decides.
func TestTaskRunner_UpdateInPlace_WhileRestarting(t *testing.T) {
	ci.Parallel(t)
	for range 4 {
		t.Run("", func(t *testing.T) {
			alloc := updateInPlaceAlloc(map[string]any{"run_for": "3ms", "exit_code": 1})
			alloc.Job.TaskGroups[0].RestartPolicy = &structs.RestartPolicy{Attempts: 100000, Interval: time.Hour, Delay: time.Millisecond, Mode: structs.RestartPolicyModeFail}
			conf, cleanup := testTaskRunnerConfig(t, alloc, alloc.Job.TaskGroups[0].Tasks[0].Name)
			defer cleanup()
			conf.StateDB = cstate.NewMemDB(conf.Logger)
			tr, err := NewTaskRunner(conf)
			must.NoError(t, err)
			go tr.Run()

			stop := time.Now().Add(5 * time.Second)
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for time.Now().Before(stop) {
					_ = tr.Restart(context.Background(), structs.NewTaskEvent(structs.TaskRestartSignal), false)
					time.Sleep(time.Duration(rand.Intn(20)) * time.Millisecond)
				}
			}()
			for time.Now().Before(stop) {
				tr.Update(changed(alloc, func(tg *structs.TaskGroup, task *structs.Task) {
					mode := []string{structs.RestartPolicyModeFail, structs.RestartPolicyModeDelay}[rand.Intn(2)]
					tg.RestartPolicy = &structs.RestartPolicy{Attempts: 100000 + rand.Intn(9), Interval: time.Hour, Delay: time.Duration(rand.Intn(3)) * time.Millisecond, Mode: mode}
					task.KillTimeout, task.KillSignal = time.Duration(rand.Intn(50))*time.Millisecond, "SIGTERM"
					task.LogConfig = &structs.LogConfig{MaxFiles: 1 + rand.Intn(5), MaxFileSizeMB: 1 + rand.Intn(5)}
				}))
				time.Sleep(time.Duration(rand.Intn(5)) * time.Millisecond)
			}
			wg.Wait()
			must.Greater(t, uint64(20), tr.TaskState().Restarts)
			for _, event := range tr.TaskState().Events {
				must.NotEq(t, structs.TaskHookFailed, event.Type, must.Sprint(event.DisplayMessage, event.Details))
			}
			tr.Update(changed(alloc, func(tg *structs.TaskGroup, _ *structs.Task) {
				tg.RestartPolicy = &structs.RestartPolicy{Attempts: 0, Interval: time.Minute, Mode: structs.RestartPolicyModeFail}
			}))
			testWaitForTaskToDie(t, tr)
			must.True(t, tr.TaskState().Failed)
			tr.Update(alloc) // an ended task
			_ = tr.Kill(context.Background(), structs.NewTaskEvent(structs.TaskKilling))
			tr.Update(alloc)
		})
	}
}

// Updates arrive while the task is being killed: it ends, and nothing starts it again.
func TestTaskRunner_UpdateInPlace_WhileKilled(t *testing.T) {
	ci.Parallel(t)
	for range 15 {
		alloc := updateInPlaceAlloc(map[string]any{"run_for": "100s"})
		alloc.Job.TaskGroups[0].RestartPolicy = &structs.RestartPolicy{Attempts: 1000, Interval: time.Hour, Delay: time.Millisecond, Mode: structs.RestartPolicyModeFail}
		conf, cleanup := testTaskRunnerConfig(t, alloc, alloc.Job.TaskGroups[0].Tasks[0].Name)
		tr, err := NewTaskRunner(conf)
		must.NoError(t, err)
		go tr.Run()
		testWaitForTaskToStart(t, tr)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := range 200 {
				tr.Update(changed(alloc, func(_ *structs.TaskGroup, task *structs.Task) {
					task.KillTimeout, task.ShutdownDelay = time.Duration(i), time.Duration(i%5)*time.Millisecond
					task.LogConfig.MaxFiles = 1 + i%7
				}))
				time.Sleep(100 * time.Microsecond)
			}
		}()
		time.Sleep(time.Duration(rand.Intn(15)) * time.Millisecond)
		must.NoError(t, tr.Kill(context.Background(), structs.NewTaskEvent(structs.TaskKilling)))
		testWaitForTaskToDie(t, tr)
		<-done
		must.Eq(t, uint64(0), tr.TaskState().Restarts)
		cleanup()
	}
}

// What a task does that waits for its next attempt when the policy changes.
func TestTaskRunner_UpdateInPlace_WhileWaiting(t *testing.T) {
	ci.Parallel(t)
	alloc := updateInPlaceAlloc(map[string]any{"run_for": "5ms", "exit_code": 1})
	alloc.Job.TaskGroups[0].RestartPolicy = &structs.RestartPolicy{Attempts: 1, Interval: time.Hour, Delay: 5 * time.Second, Mode: structs.RestartPolicyModeDelay}
	conf, cleanup := testTaskRunnerConfig(t, alloc, alloc.Job.TaskGroups[0].Tasks[0].Name)
	defer cleanup()
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	go tr.Run()
	defer func() { _ = tr.Kill(context.Background(), structs.NewTaskEvent("cleanup")) }()
	time.Sleep(2 * time.Second)
	begin := time.Now()
	tr.Update(changed(alloc, func(tg *structs.TaskGroup, _ *structs.Task) {
		tg.RestartPolicy = &structs.RestartPolicy{Attempts: 100, Interval: 5 * time.Second, Delay: time.Millisecond, Mode: structs.RestartPolicyModeDelay}
	}))
	for tr.TaskState().Restarts < 4 && time.Since(begin) < 15*time.Second {
		time.Sleep(5 * time.Millisecond)
	}
	t.Logf("4 restarts after %v, now %d", time.Since(begin), tr.TaskState().Restarts)
}
