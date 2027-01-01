// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package check_test

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// The main task fails, the client reports "failed", and the allocation is replaced after 10 seconds
// although the delay is 5 minutes. A task that runs after it ends later. The checker has to see
// the replacement, whatever still ran.
func TestReplacements_WhilePoststopRuns(t *testing.T) {
	ci.Parallel(t)
	for name, poststop := range map[string]time.Duration{"ended before": 5 * time.Second, "ended after": time.Minute} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			failed := time.Now().Add(-time.Hour)
			job := mock.BatchJob()
			tg := job.TaskGroups[0]
			tg.ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 1, Interval: time.Hour, Delay: 5 * time.Minute, DelayFunction: "constant"}
			post := tg.Tasks[0].Copy()
			post.Name, post.Lifecycle = "post", &structs.TaskLifecycleConfig{Hook: "poststop"}
			tg.Tasks = append(tg.Tasks, post)
			alloc := func(created time.Time) *structs.Allocation {
				a := mock.BatchAlloc()
				a.ID, a.Job, a.JobID, a.CreateTime = uuid.Generate(), job, job.ID, created.UnixNano()
				return a
			}
			end := func(at time.Time, fails bool) *structs.TaskState {
				return &structs.TaskState{State: "dead", Failed: fails, StartedAt: failed.Add(-time.Minute), FinishedAt: at}
			}
			old, next := alloc(failed.Add(-time.Minute)), alloc(failed.Add(10*time.Second))
			old.ClientStatus, old.DesiredStatus, old.NextAllocation, next.PreviousAllocation = "failed", "stop", next.ID, old.ID
			old.TaskStates = map[string]*structs.TaskState{"web": end(failed, true), "post": end(failed.Add(poststop), false)}
			found := check.Replacements(&check.Cluster{Jobs: []*structs.Job{job}, Allocs: []*structs.Allocation{old, next}})
			must.Len(t, 1, found)
		})
	}
}

// g[0] was lost, and its client may run it for one minute, the kill timeout and the 15 seconds
// for the end of a killed process. The scheduler takes that time as over when no more than its
// window is left: a replacement that comes then is right, and one that comes earlier is a fault.
func TestReplacements_LostWithinTheWindow(t *testing.T) {
	ci.Parallel(t)
	for name, c := range map[string]struct {
		left time.Duration
		want []string
	}{
		"after the time":       {left: 0, want: []string{}},
		"at the window":        {left: scheduler.RescheduleWindowSize, want: []string{}},
		"just before it":       {left: scheduler.RescheduleWindowSize + time.Millisecond, want: []string{"P9/held"}},
		"as soon as it's lost": {left: time.Minute, want: []string{"P9/held"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, func(j *simtest.JobSpec) { plain(j); j.Groups[0].StopAfter = time.Minute })
			lost := time.Now().Add(-time.Hour)
			next := w.alloc(w.n1, 0)
			next.ID, next.PreviousAllocation = uuid.Generate(), w.a0.ID
			next.CreateTime = lost.Add(time.Minute + 5*time.Second + 15*time.Second - c.left).UnixNano()
			w.a0.ClientStatus, w.a0.DesiredStatus, w.a0.NextAllocation = "lost", "stop", next.ID
			w.Lost = map[string]check.Moment{w.a0.ID: {Time: lost}}
			w.Allocs = append(w.Allocs, next)
			must.Eq(t, c.want, kinds(check.Replacements(w.Cluster)))
		})
	}
}
