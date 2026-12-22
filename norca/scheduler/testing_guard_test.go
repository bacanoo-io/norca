// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestStateGuard writes to objects of a state in the ways a scheduler could, and
// checks that the guard names the object and the field.
func TestStateGuard(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name  string
		write func(*structs.Node, *structs.Allocation)
		field string
	}{
		{name: "nothing", write: func(*structs.Node, *structs.Allocation) {}},
		{name: "a field", field: "Status", write: func(n *structs.Node, _ *structs.Allocation) {
			n.Status = structs.NodeStatusDown
		}},
		{name: "behind a pointer", field: "NodeResources", write: func(n *structs.Node, _ *structs.Allocation) {
			n.NodeResources.Networks[0].MBits++
		}},
		{name: "in a map", field: "Attributes", write: func(n *structs.Node, _ *structs.Allocation) {
			n.Attributes["new"] = "value"
		}},
		{name: "behind the end of a slice", field: "AllocStates", write: func(_ *structs.Node, a *structs.Allocation) {
			_ = append(a.AllocStates, &structs.AllocState{})
		}},
		{name: "in the job of an allocation", field: "Job", write: func(_ *structs.Node, a *structs.Allocation) {
			a.Job.TaskGroups[0].Count++
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := state.TestStateStore(t)
			node, alloc := mock.Node(), mock.Alloc()
			alloc.AllocStates = make([]*structs.AllocState, 0, 1)
			must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 100, node))
			must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 101, []*structs.Allocation{alloc}))
			node, err := store.NodeByID(nil, node.ID)
			must.NoError(t, err)
			alloc, err = store.AllocByID(nil, alloc.ID)
			must.NoError(t, err)

			guard, err := NewStateGuard(store)
			must.NoError(t, err)
			tc.write(node, alloc)
			changed := guard.Changed()
			if tc.field == "" {
				must.SliceEmpty(t, changed)
				return
			}
			must.Len(t, 1, changed)
			must.StrContains(t, changed[0], "field "+tc.field)
		})
	}
}

// TestSchedulers_KeepStoredSlices: a scheduler that appends to a slice of a
// stored job or allocation must not write into the capacity the slice has left:
// another scheduler may do the same at that moment.
func TestSchedulers_KeepStoredSlices(t *testing.T) {
	ci.Parallel(t)

	store := state.TestStateStore(t)
	alloc := mock.Alloc()
	alloc.AllocStates = make([]*structs.AllocState, 0, 1)
	tg := alloc.Job.TaskGroups[0]
	tg.Constraints = make(structs.Constraints, 0, 1)
	tg.Tasks[0].Constraints = structs.Constraints{{LTarget: "${attr.kernel.name}", RTarget: "linux", Operand: "="}}
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 101, []*structs.Allocation{alloc}))
	alloc, err := store.AllocByID(nil, alloc.ID)
	must.NoError(t, err)
	guard, err := NewStateGuard(store)
	must.NoError(t, err)

	NewEvalEligibility().SetJob(alloc.Job)
	plan := (&structs.Evaluation{Namespace: alloc.Namespace, JobID: alloc.JobID}).MakePlan(alloc.Job)
	plan.AppendStoppedAlloc(alloc, "a reason", structs.AllocClientStatusLost, "")
	alloc.Copy().AppendState(structs.AllocStateFieldClientStatus, structs.AllocClientStatusUnknown)
	must.SliceEmpty(t, guard.Changed())
}

// TestHarness_WithoutTest: the servers plan with a harness that has no test, for the
// plan of a job and for the summaries of the jobs.
func TestHarness_WithoutTest(t *testing.T) {
	ci.Parallel(t)

	store, _ := testContext(t)
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 100, mock.Node()))
	job := mock.Job()
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 101, nil, job))
	eval := &structs.Evaluation{
		ID: uuid.Generate(), Namespace: job.Namespace, JobID: job.ID, Type: job.Type, Priority: job.Priority,
		TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending, AnnotatePlan: true,
	}
	must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, 102, []*structs.Evaluation{eval}))
	snap, err := store.Snapshot()
	must.NoError(t, err)

	planner := &Harness{State: &snap.StateStore}
	sched, err := NewScheduler(job.Type, testlog.HCLogger(t), nil, snap, planner)
	must.NoError(t, err)
	must.NoError(t, sched.Process(eval))
	must.Len(t, 1, planner.Plans)
	must.MapNotEmpty(t, planner.Plans[0].NodeAllocation)
}
