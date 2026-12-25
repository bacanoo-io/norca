// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"time"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
)

// simApplier hands the plan applier to the simulation of the schedulers
// (scheduler/simtest). Evaluate is the function the leader runs. Request does
// what applyPlanTraced does before the write goes to Raft, without the identities
// of the tasks, which no scheduler reads.
type simApplier struct {
	pool *EvaluatePool
	snap *state.StateSnapshot
}

func newSimApplier() simtest.Applier {
	return &simApplier{pool: NewEvaluatePool(2, workerPoolBufferSize)}
}

func (a *simApplier) Close() { a.pool.Shutdown() }

func (a *simApplier) Evaluate(snap *state.StateSnapshot, plan *structs.Plan) (*structs.PlanResult, error) {
	a.snap = snap
	return evaluatePlan(a.pool, snap, plan, log.NewNullLogger())
}

func (a *simApplier) Request(plan *structs.Plan, result *structs.PlanResult, now time.Time) *structs.ApplyPlanResultsRequest {
	at := now.UTC().UnixNano()
	req := &structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Job: plan.Job},
		Deployment:         result.Deployment.Copy(),
		DeploymentUpdates:  result.DeploymentUpdates,
		IneligibleNodes:    result.IneligibleNodes,
		PlacesGone:         result.PlacesGone,
		EvalID:             plan.EvalID,
		UpdatedAt:          at,
	}
	for _, allocs := range result.NodeUpdate {
		for _, alloc := range allocs {
			req.AllocsStopped = append(req.AllocsStopped, normalizeStoppedAlloc(alloc, at))
		}
	}
	// Raft encodes the request: nothing in the state is shared with the plan
	for _, allocs := range result.NodeAllocation {
		for _, alloc := range allocs {
			req.AllocsUpdated = append(req.AllocsUpdated, alloc.Copy())
		}
	}
	updateAllocTimestamps(req.AllocsUpdated, at)
	preempted := map[structs.NamespacedID]struct{}{}
	for _, allocs := range result.NodePreemptions {
		for _, alloc := range allocs {
			req.AllocsPreempted = append(req.AllocsPreempted, normalizePreemptedAlloc(alloc, at))
			appendNamespacedJobID(preempted, alloc)
		}
	}
	for id := range preempted {
		job, _ := a.snap.JobByID(nil, id.Namespace, id.ID)
		if job == nil {
			continue
		}
		req.PreemptionEvals = append(req.PreemptionEvals, &structs.Evaluation{
			ID: uuid.Generate(), Namespace: job.Namespace, TriggeredBy: structs.EvalTriggerPreemption, JobID: job.ID,
			Type: job.Type, Priority: job.Priority, Status: structs.EvalStatusPending, CreateTime: at, ModifyTime: at,
		})
	}
	copyPlanResultsJobs(req)
	return req
}
