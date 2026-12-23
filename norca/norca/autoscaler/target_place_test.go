// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An allocation that ended counts for its group as in the scheduler, which places
// another one for each that does not. Work of a batch job that is done stays done when
// the allocation is stopped or preempted afterwards.
func TestTargetState_Existing_Ended(t *testing.T) {
	ci.Parallel(t)
	const (
		run, stop, evict = structs.AllocDesiredStatusRun, structs.AllocDesiredStatusStop, structs.AllocDesiredStatusEvict
		complete, failed = structs.AllocClientStatusComplete, structs.AllocClientStatusFailed
	)
	event := func(name string) *structs.TaskEvent { return structs.NewTaskEvent(name) }

	for name, tc := range map[string]struct {
		jobType, desired, client string
		killed                   bool
		expected                 int64
	}{
		"batch, finished":                      {jobType: structs.JobTypeBatch, desired: run, client: complete, expected: 1},
		"batch, finished, then stopped":        {jobType: structs.JobTypeBatch, desired: stop, client: complete, expected: 1},
		"batch, finished, then preempted":      {jobType: structs.JobTypeBatch, desired: evict, client: complete, expected: 1},
		"batch, stopped before it finished":    {jobType: structs.JobTypeBatch, desired: stop, client: complete, killed: true},
		"batch, preempted before it finished":  {jobType: structs.JobTypeBatch, desired: evict, client: complete, killed: true},
		"batch, failed, then preempted":        {jobType: structs.JobTypeBatch, desired: evict, client: failed},
		"service, finished":                    {jobType: structs.JobTypeService, desired: run, client: complete},
		"service, finished, then preempted":    {jobType: structs.JobTypeService, desired: evict, client: complete},
		"service, failed, not placed again":    {jobType: structs.JobTypeService, desired: run, client: failed, expected: 1},
		"service, failed, preempted afterward": {jobType: structs.JobTypeService, desired: evict, client: failed},
	} {
		t.Run(name, func(t *testing.T) {
			job := &structs.Job{ID: "job", Type: tc.jobType, TaskGroups: []*structs.TaskGroup{{
				Name: "web", Count: 3, Tasks: []*structs.Task{{Name: "web"}}, ReschedulePolicy: &structs.ReschedulePolicy{},
			}}}
			alloc := instanceAlloc(time.Now(), tc.client, time.Minute, 2*time.Minute)
			alloc.ID, alloc.Job, alloc.DesiredStatus = "ended", job, tc.desired
			state := alloc.TaskStates["web"]
			state.Failed = tc.client == failed
			state.Events = []*structs.TaskEvent{event(structs.TaskStarted), event(structs.TaskTerminated)}
			if tc.killed {
				state.Events = append(state.Events, event(structs.TaskKilled))
			}

			target := &targetState{desired: 3, job: job, instances: []*structs.Allocation{alloc}}
			must.Eq(t, tc.expected, target.existing())
		})
	}
}
