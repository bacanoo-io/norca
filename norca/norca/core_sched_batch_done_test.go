// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"math"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// All work of a batch job is done, that of one allocation just before a drain stopped
// it. The garbage collection leaves the allocations while the job is there, so that a
// later evaluation starts nothing, also when the count went up and down in between.
func TestCoreScheduler_EvalGC_BatchWorkDone(t *testing.T) {
	ci.Parallel(t)
	for _, scaled := range []bool{false, true} {
		h := scheduler.NewHarness(t)
		h.OptimizePlan(true)
		nodes := []*structs.Node{mock.Node(), mock.Node()}
		for _, n := range nodes {
			must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		}
		job := mock.BatchJob()
		job.TaskGroups[0].Count, job.TaskGroups[0].Networks = 2, nil
		must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

		eval := func() {
			e := &structs.Evaluation{Namespace: job.Namespace, ID: uuid.Generate(), Priority: job.Priority, Type: job.Type,
				TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID, Status: structs.EvalStatusPending}
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{e}))
			must.NoError(t, h.Process(scheduler.NewBatchScheduler, e))
			done := h.Evals[len(h.Evals)-1].Copy()
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{done}))
		}
		allocs := func() []*structs.Allocation {
			out, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
			must.NoError(t, err)
			return out
		}
		finish := func() {
			for _, a := range allocs() {
				if a.ClientTerminalStatus() {
					continue
				}
				up := a.Copy()
				up.ClientStatus = structs.AllocClientStatusComplete
				up.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: time.Now(), Events: []*structs.TaskEvent{
					structs.NewTaskEvent(structs.TaskStarted), structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(0)}}}
				must.NoError(t, h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{up}))
			}
		}
		scale := func(count int) {
			_, err := h.State.ScaleJob(structs.MsgTypeTestSetup, h.NextIndex(), job.Namespace, job.ID, "web", count, time.Now().UnixNano())
			must.NoError(t, err)
			eval()
		}

		eval()
		must.Len(t, 2, allocs())
		for _, n := range nodes {
			must.NoError(t, h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, h.NextIndex(), n.ID, structs.NodeSchedulingIneligible, time.Now().Unix(), nil, false))
		}
		must.NoError(t, h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, h.NextIndex(),
			map[string]*structs.DesiredTransition{allocs()[0].ID: {Migrate: pointer.Of(true)}}, nil))
		eval()
		finish()
		for _, n := range nodes {
			must.NoError(t, h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, h.NextIndex(), n.ID, structs.NodeSchedulingEligible, time.Now().Unix(), nil, false))
		}
		want := 2
		if scaled {
			scale(3)
			finish()
			want = 3
			scale(2)
		}
		must.Len(t, want, allocs())

		snap, err := h.State.Snapshot()
		must.NoError(t, err)
		core := &CoreScheduler{snap: snap, logger: testlog.HCLogger(t)}
		evals, err := h.State.EvalsByJob(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.SliceNotEmpty(t, evals)
		for _, e := range evals {
			_, collected, err := core.gcEval(e, math.MaxUint64, false)
			must.NoError(t, err)
			must.SliceEmpty(t, collected, must.Sprintf("scaled: %v", scaled))
		}
		eval()
		eval()
		must.Len(t, want, allocs())
	}
}
