// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An allocation that ran longer than max_delay begins a new series of delays, which is the
// same as the first one, however far that was.
func TestUpdateRescheduleTracker_NewSeries(t *testing.T) {
	ci.Parallel(t)
	const s = time.Second
	want := map[string][]time.Duration{
		"constant":    {5 * s, 5 * s, 5 * s, 5 * s, 5 * s, 5 * s, 5 * s, 5 * s},
		"exponential": {5 * s, 10 * s, 20 * s, 40 * s, 80 * s, 90 * s, 90 * s, 90 * s},
		"fibonacci":   {5 * s, 5 * s, 10 * s, 15 * s, 25 * s, 40 * s, 65 * s, 90 * s},
	}
	for function, delays := range want {
		for before := range 9 {
			for _, unlimited := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s after %d, unlimited %v", function, before, unlimited), func(t *testing.T) {
					policy := &structs.ReschedulePolicy{Unlimited: unlimited, Delay: 5 * s, DelayFunction: function, MaxDelay: 90 * s}
					if !unlimited {
						policy.Attempts, policy.Interval = 100, 24*time.Hour
					}
					job := &structs.Job{TaskGroups: []*structs.TaskGroup{{Name: "web", ReschedulePolicy: policy}}}
					alloc := &structs.Allocation{Job: job, TaskGroup: "web"}
					now := time.Now()
					var got []time.Duration
					for i := range before + len(delays) {
						ran := s
						if i == before {
							ran = time.Hour
						}
						ended := now.Add(ran)
						alloc.ClientStatus = structs.AllocClientStatusFailed
						alloc.TaskStates = map[string]*structs.TaskState{"t": {State: structs.TaskStateDead, StartedAt: now, FinishedAt: ended}}
						delay := alloc.NextDelay()
						if i >= before {
							got = append(got, delay)
						}
						now = ended.Add(delay)
						next := &structs.Allocation{Job: job, TaskGroup: "web"}
						updateRescheduleTracker(next, alloc, now)
						alloc = next
					}
					must.Eq(t, delays, got)
				})
			}
		}
	}
}
