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

// The servers refuse every plan of a system job. One evaluation waits then, for any class, and
// goes on when it is woken: once for each time, and until the plan is accepted. The same holds
// for the allocations of a job that is stopped or gone.
func TestSystemSched_OutOfTriesWithoutProgress(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		before func(*testing.T, *Harness, *structs.Job) // the job is placed before
		runs   int                                      // allocations at the end
	}{
		"to place": {runs: 3},
		"to stop": {before: func(t *testing.T, h *Harness, job *structs.Job) {
			stopped := job.Copy()
			stopped.Stop = true
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, stopped))
		}},
		"job is gone": {before: func(t *testing.T, h *Harness, job *structs.Job) {
			must.NoError(t, h.State.DeleteJob(h.NextIndex(), job.Namespace, job.ID))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := NewHarness(t)
			for range 3 {
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), mock.Node()))
			}
			job := mock.SystemJob()
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
			run := func(eval *structs.Evaluation) *structs.Evaluation {
				h.Evals, h.CreateEvals = nil, nil
				must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
				must.NoError(t, h.Process(NewSystemScheduler, eval))
				must.Len(t, 1, h.Evals)
				return h.Evals[0]
			}
			registered := func() *structs.Evaluation {
				return &structs.Evaluation{
					ID: uuid.Generate(), Namespace: job.Namespace, JobID: job.ID, Type: job.Type, Priority: job.Priority,
					TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending,
				}
			}
			if tc.before != nil {
				run(registered())
				tc.before(t, h, job)
			}

			h.Planner = &RejectPlan{h}
			next := registered()
			for range 3 {
				done := run(next)
				must.Eq(t, structs.EvalStatusFailed, done.Status)
				must.Eq(t, "", done.NextEval)
				must.Len(t, 1, h.CreateEvals)
				blocked := h.CreateEvals[0]
				must.Eq(t, blocked.ID, done.BlockedEval)
				must.Eq(t, structs.EvalStatusBlocked, blocked.Status)
				must.Eq(t, structs.EvalTriggerMaxPlans, blocked.TriggeredBy)
				must.Eq(t, blockedEvalMaxPlanDesc, blocked.StatusDescription)
				must.MapEmpty(t, blocked.ClassEligibility)
				next = blocked.Copy()
			}

			h.Planner = nil
			done := run(next)
			must.Eq(t, structs.EvalStatusComplete, done.Status)
			must.SliceEmpty(t, h.CreateEvals)
			allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
			must.NoError(t, err)
			must.Len(t, tc.runs, slices.DeleteFunc(allocs, (*structs.Allocation).ServerTerminalStatus))
		})
	}
}
