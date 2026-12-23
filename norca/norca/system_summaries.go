// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"fmt"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-version"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// versionCheck answers whether the servers have a version, as scheduler.Planner does.
type versionCheck func(min *version.Version, checkFailed bool) bool

// countPlanner is the planner of queuedOfJob: it keeps the plan.
type countPlanner struct {
	*scheduler.Harness
	meets versionCheck
}

// ServersMeetMinimumVersion decides about allocations of disconnected clients.
func (p *countPlanner) ServersMeetMinimumVersion(min *version.Version, checkFailed bool) bool {
	return p.meets(min, checkFailed)
}

// queuedForSummaries counts the allocations of each job that are still to be placed, as an
// evaluation of the job would find them now. It returns the jobs whose summary has another
// number.
func queuedForSummaries(ctx context.Context, logger hclog.Logger, store *state.StateStore,
	meets versionCheck) ([]*structs.JobQueuedAllocations, error) {
	snap, err := store.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("unable to create snapshot: %v", err)
	}
	// The scheduler needs the summaries, and they are what may be wrong
	repaired, err := snap.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("unable to create snapshot: %v", err)
	}
	index, err := snap.LatestIndex()
	if err != nil {
		return nil, err
	}
	if err := repaired.ReconcileJobSummaries(index, nil); err != nil {
		return nil, err
	}
	iter, err := snap.Jobs(nil)
	if err != nil {
		return nil, err
	}
	var out []*structs.JobQueuedAllocations
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		job := raw.(*structs.Job)
		if job.IsParameterized() || job.IsPeriodic() {
			continue // its children have the allocations
		}
		queued, err := queuedOfJob(logger, repaired, job, meets)
		if err != nil {
			return nil, fmt.Errorf("job %q in namespace %q: %v", job.ID, job.Namespace, err)
		}
		summary, err := snap.JobSummaryByID(nil, job.Namespace, job.ID)
		if err != nil {
			return nil, err
		}
		counted := &structs.JobQueuedAllocations{Namespace: job.Namespace, JobID: job.ID, Queued: queued, JobIndex: job.ModifyIndex}
		differs := false
		for _, tg := range job.TaskGroups {
			stored := 0
			if summary != nil {
				stored = summary.Summary[tg.Name].Queued
			}
			differs = differs || stored != queued[tg.Name]
		}
		if summary != nil {
			counted.SummaryIndex = summary.ModifyIndex
		}
		if differs {
			out = append(out, counted)
		}
	}
	return out, nil
}

// queuedOfJob runs the scheduler for a job, and counts by task group what it would place and
// what it finds no place for. Nothing of the plan stays: a job of a lower priority that would
// be preempted runs on for the count of the next job.
func queuedOfJob(logger hclog.Logger, snap *state.StateSnapshot, job *structs.Job, meets versionCheck) (map[string]int, error) {
	own, err := snap.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("unable to create snapshot: %v", err)
	}
	planner := &countPlanner{Harness: &scheduler.Harness{State: &own.StateStore}, meets: meets}
	eval := &structs.Evaluation{
		ID:             uuid.Generate(),
		Namespace:      job.Namespace,
		Priority:       job.Priority,
		Type:           job.Type,
		TriggeredBy:    structs.EvalTriggerJobRegister,
		JobID:          job.ID,
		JobModifyIndex: job.JobModifyIndex + 1,
		Status:         structs.EvalStatusPending,
		AnnotatePlan:   true, // so there is a plan also when nothing is to do
	}
	if err := own.UpsertEvals(structs.IgnoreUnknownTypeFlag, 100, []*structs.Evaluation{eval}); err != nil {
		return nil, err
	}
	sched, err := scheduler.NewScheduler(eval.Type, logger, nil, own, planner)
	if err != nil {
		return nil, err
	}
	if err := sched.Process(eval); err != nil {
		return nil, err
	}
	if plans, evals := len(planner.Plans), len(planner.Evals); plans != 1 || evals != 1 {
		return nil, fmt.Errorf("the scheduler made %d plans and %d updates of the evaluation, not one of each", plans, evals)
	}
	queued := make(map[string]int, len(job.TaskGroups))
	for _, allocs := range planner.Plans[0].NodeAllocation {
		for _, alloc := range allocs {
			// The plan has also what only changes: an update in place, or an allocation
			// whose client is disconnected
			if existing, err := snap.AllocByID(nil, alloc.ID); err != nil {
				return nil, err
			} else if existing == nil {
				queued[alloc.TaskGroup]++
			}
		}
	}
	for group, n := range planner.Evals[0].QueuedAllocations {
		queued[group] += n
	}
	return queued, nil
}
