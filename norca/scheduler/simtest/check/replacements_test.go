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
