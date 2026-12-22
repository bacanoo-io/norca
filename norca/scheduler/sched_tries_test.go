// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/hashicorp/go-version"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// oneNodePlanner takes one node of each plan and refuses the others.
type oneNodePlanner struct{ h *Harness }

func (p *oneNodePlanner) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, State, error) {
	node := slices.Min(slices.Collect(maps.Keys(plan.NodeAllocation)))
	index := p.h.NextIndex()
	result := &structs.PlanResult{
		NodeAllocation: map[string][]*structs.Allocation{node: plan.NodeAllocation[node]},
		AllocIndex:     index,
	}
	err := p.h.State.UpsertPlanResults(structs.MsgTypeTestSetup, index, &structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Job: plan.Job, Alloc: plan.NodeAllocation[node]},
		EvalID:             plan.EvalID,
	})
	if err != nil {
		return nil, nil, err
	}
	if len(plan.NodeAllocation) == 1 {
		return result, nil, nil
	}
	result.RefreshIndex = index
	snap, err := p.h.State.Snapshot()
	return result, snap, err
}

func (p *oneNodePlanner) UpdateEval(*structs.Evaluation) error  { return nil }
func (p *oneNodePlanner) CreateEval(*structs.Evaluation) error  { return nil }
func (p *oneNodePlanner) ReblockEval(*structs.Evaluation) error { return nil }
func (p *oneNodePlanner) ServersMeetMinimumVersion(*version.Version, bool) bool {
	return true
}

// Each plan of an evaluation is applied for one node only, until the evaluation
// has used all of its plans. What is left is placed by the evaluation it
// leaves behind: one that waits for a system job, a blocked one for a service.
func TestScheduler_OutOfTriesGoesOn(t *testing.T) {
	ci.Parallel(t)

	system := mock.SystemJob()
	service := mock.Job()
	service.TaskGroups[0].Count = 60
	service.TaskGroups[0].Tasks[0].Resources.CPU = 3000 // one for each node
	for _, job := range []*structs.Job{system, service} {
		t.Run(job.Type, func(t *testing.T) {
			h := NewHarness(t)
			for range 60 {
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), mock.Node()))
			}
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
			h.Planner = &oneNodePlanner{h}
			running := func() int {
				allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
				must.NoError(t, err)
				return len(allocs)
			}
			run := func(eval *structs.Evaluation) *structs.Evaluation {
				must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
				var factory Factory = NewServiceScheduler
				if job.Type == structs.JobTypeSystem {
					factory = NewSystemScheduler
				}
				must.NoError(t, h.Process(factory, eval))
				return h.Evals[len(h.Evals)-1]
			}

			done := run(&structs.Evaluation{
				ID: uuid.Generate(), Namespace: job.Namespace, JobID: job.ID, Type: job.Type, Priority: job.Priority,
				TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending,
			})
			must.Eq(t, structs.EvalStatusFailed, done.Status)
			must.Eq(t, 50, running())
			must.Len(t, 1, h.CreateEvals)
			next := h.CreateEvals[0]
			if job.Type == structs.JobTypeSystem {
				must.Eq(t, structs.EvalStatusPending, next.Status)
				must.Eq(t, time.Minute, next.Wait)
				must.Eq(t, next.ID, done.NextEval)
			} else {
				must.Eq(t, structs.EvalStatusBlocked, next.Status)
				must.Eq(t, structs.EvalTriggerMaxPlans, next.TriggeredBy)
				must.Eq(t, next.ID, done.BlockedEval)
			}

			done = run(next.Copy())
			must.Eq(t, structs.EvalStatusComplete, done.Status)
			must.Eq(t, 60, running())
			must.Len(t, 1, h.CreateEvals)
		})
	}
}

// A system job for which the servers refuse every plan does not try for ever.
func TestSystemSched_OutOfTriesWithoutProgress(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), mock.Node()))
	job := mock.SystemJob()
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	h.Planner = &RejectPlan{h}
	must.NoError(t, h.Process(NewSystemScheduler, &structs.Evaluation{
		ID: uuid.Generate(), Namespace: job.Namespace, JobID: job.ID, Type: job.Type, Priority: job.Priority,
		TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending,
	}))
	must.Eq(t, structs.EvalStatusFailed, h.Evals[0].Status)
	must.Len(t, 0, h.CreateEvals)
}
