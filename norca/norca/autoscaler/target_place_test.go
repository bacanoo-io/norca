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
		index                    uint // the count is 3
		expected                 int64
	}{
		"batch, finished":                      {jobType: structs.JobTypeBatch, desired: run, client: complete, expected: 1},
		"batch, finished, then stopped":        {jobType: structs.JobTypeBatch, desired: stop, client: complete, expected: 1},
		"batch, finished, then preempted":      {jobType: structs.JobTypeBatch, desired: evict, client: complete, expected: 1},
		"batch, stopped before it finished":    {jobType: structs.JobTypeBatch, desired: stop, client: complete, killed: true},
		"batch, preempted before it finished":  {jobType: structs.JobTypeBatch, desired: evict, client: complete, killed: true},
		"batch, failed, then preempted":        {jobType: structs.JobTypeBatch, desired: evict, client: failed},
		"batch, stopped by its client":         {jobType: structs.JobTypeBatch, desired: run, client: complete, killed: true},
		"batch, stopped, then poststop fails":  {jobType: structs.JobTypeBatch, desired: run, client: failed, killed: true, expected: 1},
		"batch, failed, not placed again":      {jobType: structs.JobTypeBatch, desired: run, client: failed, expected: 1},
		"batch, finished above the count":      {jobType: structs.JobTypeBatch, desired: run, client: complete, index: 3},
		"batch, failed above the count":        {jobType: structs.JobTypeBatch, desired: run, client: failed, index: 3},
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
			alloc.ID, alloc.JobID, alloc.Name = "ended", job.ID, structs.AllocName(job.ID, "web", tc.index)
			alloc.Job, alloc.DesiredStatus = job, tc.desired
			state := alloc.TaskStates["web"]
			state.Failed = tc.client == failed && !tc.killed
			state.Events = []*structs.TaskEvent{event(structs.TaskStarted), event(structs.TaskTerminated)}
			if tc.killed {
				state.Events = append(state.Events, event(structs.TaskKilled))
				alloc.TaskStates["poststop"] = &structs.TaskState{State: structs.TaskStateDead, Failed: tc.client == failed}
			}

			target := &targetState{desired: 3, job: job, instances: []*structs.Allocation{alloc}}
			must.Eq(t, tc.expected, target.existing())
		})
	}
}

// Work of a batch job that is done counts once for its name, also while what was placed for
// it still runs: the scheduler stops that, and places nothing.
func TestTargetState_Existing_DoneTwice(t *testing.T) {
	ci.Parallel(t)
	job := &structs.Job{ID: "job", Type: structs.JobTypeBatch, TaskGroups: []*structs.TaskGroup{{
		Name: "web", Count: 3, Tasks: []*structs.Task{{Name: "web"}}, ReschedulePolicy: &structs.ReschedulePolicy{},
	}}}
	alloc := func(id string, index uint, client string) *structs.Allocation {
		a := instanceAlloc(time.Now(), client, time.Minute, 2*time.Minute)
		a.ID, a.JobID, a.Name = id, job.ID, structs.AllocName(job.ID, "web", index)
		a.Job, a.DesiredStatus = job, structs.AllocDesiredStatusRun
		a.TaskStates["web"].Events = []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated)}
		return a
	}
	preempted := alloc("preempted", 0, structs.AllocClientStatusComplete)
	preempted.DesiredStatus = structs.AllocDesiredStatusEvict
	target := &targetState{desired: 3, job: job, instances: []*structs.Allocation{
		preempted, alloc("again", 0, structs.AllocClientStatusRunning), alloc("other", 1, structs.AllocClientStatusRunning)}}
	must.Eq(t, 2, target.existing())

	// Work that was interrupted keeps its place when it is not done again
	lost := alloc("lost", 2, structs.AllocClientStatusLost)
	lost.DesiredStatus = structs.AllocDesiredStatusStop
	target.instances = append(target.instances, lost)
	must.Eq(t, 2, target.existing())
	job.TaskGroups[0].ReschedulePolicy.Interrupted = structs.RescheduleInterruptedFail
	must.Eq(t, 3, target.existing())

	// So does work that failed for good in an older version
	job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: structs.RescheduleInterruptedFail}
	lost.ClientStatus, lost.DesiredStatus = structs.AllocClientStatusFailed, structs.AllocDesiredStatusRun
	lost.Job = job.Copy()
	job.Version, job.WorkVersions = job.Version+1, map[string]uint64{"web": job.Version}
	must.Eq(t, 3, target.existing())
	job.TaskGroups[0].ReschedulePolicy.Interrupted = structs.RescheduleInterruptedRerun
	must.Eq(t, 2, target.existing())
}
