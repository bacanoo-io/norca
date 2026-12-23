// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// fails reports the running allocations of the newest version with these indexes as
// failed. Their health stays as it is, as with a client.
func (r *modelRun) fails(indexes ...int) {
	r.t.Helper()
	var reports []*structs.Allocation
	for _, index := range indexes {
		for _, a := range r.allocs() {
			if int(a.Index()) == index && !a.TerminalStatus() && a.Job.Version == r.job().Version {
				up := a.Copy()
				modelEnd(up, true)
				reports = append(reports, up)
			}
		}
	}
	must.Len(r.t, len(indexes), reports)
	r.report(reports)
}

// running returns the indexes of what runs of the newest version, and how many run at all.
func (r *modelRun) running() (newest []int, all int) {
	newest = []int{}
	for _, a := range r.allocs() {
		if a.TerminalStatus() {
			continue
		}
		all++
		if a.Job.Version == r.job().Version {
			newest = append(newest, int(a.Index()))
		}
	}
	return newest, all
}

func (r *modelRun) status() string { return r.deployment().Status }

// An allocation of a deployment is healthy and fails while the deployment still runs. It is
// rescheduled when its delay is over, the deployment does not end before the replacement is
// healthy, and until then it takes a place of max_parallel.
func TestReconciler_Deployment_HealthyFails(t *testing.T) {
	t.Setenv("NORCA_TEST_LOG_LEVEL", "OFF")
	run := func(name string, job *structs.Job, steps func(t *testing.T, r *modelRun)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newModelRun(t, "deployment", 1)
				defer func() {
					if t.Failed() {
						t.Log(r.steps)
					}
				}()
				r.register(job)
				r.process()
				steps(t, r)
				synctest.Wait()
			})
		})
	}
	// update makes the first version run and be healthy, and registers the next one
	update := func(r *modelRun) {
		for r.status() != structs.DeploymentStatusSuccessful {
			r.healthy(100)
			r.process()
		}
		next := r.job().Copy()
		next.TaskGroups[0].Tasks[0].Env = map[string]string{"V": "2"}
		r.register(next)
		r.process()
	}
	settles := func(t *testing.T, r *modelRun, count int) {
		t.Helper()
		for range 20 {
			r.healthy(100)
			r.process()
			r.pass(time.Minute)
		}
		newest, all := r.running()
		must.Len(t, count, newest)
		must.Eq(t, count, all)
		must.Eq(t, structs.DeploymentStatusSuccessful, r.status())
	}

	run("before the others are healthy", modelJob(3, rvUpdate(1, 0)), func(t *testing.T, r *modelRun) {
		update(r)
		r.healthy(100)
		r.process()
		newest, _ := r.running()
		must.Eq(t, []int{0, 1}, newest)
		r.fails(0)
		r.healthy(100) // web[1]
		r.process()
		newest, all := r.running()
		must.Eq(t, []int{1}, newest, must.Sprint("the failed one has the place of max_parallel"))
		must.Eq(t, 2, all)
		must.Eq(t, structs.DeploymentStatusRunning, r.status())
		r.pass(20 * time.Second)
		newest, _ = r.running()
		must.Eq(t, []int{1}, newest, must.Sprint("the delay is not over"))
		r.pass(15 * time.Second)
		newest, _ = r.running()
		must.Eq(t, []int{0, 1}, newest)
		settles(t, r, 3)
	})
	run("when the last one gets healthy", modelJob(2, rvUpdate(2, 0)), func(t *testing.T, r *modelRun) {
		r.healthy(100)
		r.fails(1)
		r.process()
		must.Eq(t, structs.DeploymentStatusRunning, r.status())
		r.pass(time.Minute)
		newest, _ := r.running()
		must.Eq(t, []int{0, 1}, newest)
		must.Eq(t, structs.DeploymentStatusRunning, r.status(), must.Sprint("the replacement is not healthy"))
		settles(t, r, 2)
	})
	for _, auto := range []bool{false, true} {
		name := map[bool]string{false: "canary, promoted by hand", true: "canary, auto_promote"}[auto]
		run(name, modelJob(2, rvUpdate(1, 1), func(tg *structs.TaskGroup) { tg.Update.AutoPromote = auto }), func(t *testing.T, r *modelRun) {
			update(r)
			newest, all := r.running()
			must.Eq(t, []int{0}, newest)
			must.Eq(t, 3, all)
			r.healthy(100)
			r.fails(0)
			r.promote() // refused: the canary does not run
			r.process()
			must.False(t, r.deployment().TaskGroups["web"].Promoted)
			r.pass(time.Minute)
			newest, all = r.running()
			must.Eq(t, []int{0}, newest, must.Sprint("another canary"))
			must.Eq(t, 3, all)
			r.healthy(100)
			r.promote() // the watcher does it with auto_promote
			must.True(t, r.deployment().TaskGroups["web"].Promoted)
			r.process()
			settles(t, r, 2)
		})
	}
	// Every allocation gets healthy and fails: no more are started than the reschedule
	// block allows, and the deployment fails
	limited := func(tg *structs.TaskGroup) {
		tg.ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 2, Interval: time.Hour, Delay: 5 * time.Second, DelayFunction: "constant"}
	}
	run("crash loop", modelJob(2, rvUpdate(2, 0), limited), func(t *testing.T, r *modelRun) {
		for range 10 {
			r.healthy(100)
			if newest, _ := r.running(); len(newest) == 2 {
				r.fails(1)
			}
			r.process()
			r.pass(time.Minute)
		}
		must.Eq(t, structs.DeploymentStatusFailed, r.status())
		must.Len(t, 4, r.allocs()) // web[0], and web[1] with two attempts more
	})
}
