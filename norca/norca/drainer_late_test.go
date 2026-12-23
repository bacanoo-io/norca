// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// lateServer is a server with a node that drains, and helpers to write allocations to that
// node as the entry of a plan does that comes behind the start of the drain.
type lateServer struct {
	*waitServer
}

func (w *lateServer) drain(spec structs.DrainSpec) {
	w.t.Helper()
	must.NoError(w.t, w.s.RPC("Node.UpdateDrain", &structs.NodeUpdateDrainRequest{NodeID: w.node.ID,
		DrainStrategy: &structs.DrainStrategy{DrainSpec: spec}, WriteRequest: structs.WriteRequest{Region: "global"}},
		&structs.NodeDrainUpdateResponse{}))
	must.Wait(w.t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		_, tracked := w.s.nodeDrainer.TrackedNodes()[w.node.ID]
		return tracked
	}), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)), must.Sprint("the drain does not start"))
}

func (w *lateServer) late(job *structs.Job) string {
	w.t.Helper()
	stored, err := w.s.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(w.t, err)
	if stored == nil {
		w.apply(structs.JobRegisterRequestType, &structs.JobRegisterRequest{Job: job, WriteRequest: structs.WriteRequest{Namespace: job.Namespace}})
		stored, err = w.s.State().JobByID(nil, job.Namespace, job.ID)
		must.NoError(w.t, err)
	}
	eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Type: job.Type, Priority: job.Priority, JobID: job.ID,
		TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusComplete}
	w.apply(structs.EvalUpdateRequestType, &structs.EvalUpdateRequest{Evals: []*structs.Evaluation{eval}})

	alloc := mock.Alloc()
	alloc.Job, alloc.JobID, alloc.Namespace, alloc.EvalID, alloc.NodeID = nil, job.ID, job.Namespace, eval.ID, w.node.ID
	alloc.TaskGroup, alloc.Name = job.TaskGroups[0].Name, structs.AllocName(job.ID, job.TaskGroups[0].Name, 0)
	alloc.CreateIndex, alloc.ModifyIndex, alloc.AllocModifyIndex = 0, 0, 0
	w.apply(structs.ApplyPlanResultsRequestType, &structs.ApplyPlanResultsRequest{EvalID: eval.ID, UpdatedAt: time.Now().UnixNano(),
		AllocUpdateRequest: structs.AllocUpdateRequest{Job: stored, AllocsUpdated: []*structs.Allocation{alloc}}})
	return alloc.ID
}

func (w *lateServer) alloc(id string) *structs.Allocation {
	w.t.Helper()
	alloc, err := w.s.State().AllocByID(nil, id)
	must.NoError(w.t, err)
	must.NotNil(w.t, alloc)
	return alloc
}

func (w *lateServer) client(id, status string) {
	w.t.Helper()
	alloc := w.alloc(id).Copy()
	alloc.ClientStatus = status
	alloc.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true), Timestamp: time.Now()}
	w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{alloc}})
}

func (w *lateServer) stopped(id string) {
	w.t.Helper()
	must.Wait(w.t, wait.InitialSuccess(wait.BoolFunc(func() bool { return w.alloc(id).ServerTerminalStatus() }),
		wait.Timeout(15*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint("the allocation is not stopped"))
}

func (w *lateServer) drains() bool {
	node, err := w.s.State().NodeByID(nil, w.node.ID)
	must.NoError(w.t, err)
	return node.DrainStrategy != nil
}

func (w *lateServer) drained() {
	w.t.Helper()
	must.Wait(w.t, wait.InitialSuccess(wait.BoolFunc(func() bool { return !w.drains() }),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint("the drain does not end"))
}

// TestDrainer_LateAllocations: a drain ends when the last allocation of the node has ended,
// also when that one came to the node after the start of the drain.
func TestDrainer_LateAllocations(t *testing.T) {
	ci.Parallel(t)

	job := func(app, kind string) *structs.Job {
		j := affJob(app)
		j.Type = kind
		if kind == structs.JobTypeSystem {
			j.TaskGroups[0].ReschedulePolicy, j.TaskGroups[0].Migrate = nil, nil
		}
		j.Canonicalize()
		return j
	}
	// setup returns a server whose first node drains and has the allocation of a service on it
	setup := func(t *testing.T, spec structs.DrainSpec) (*lateServer, *structs.Job, string) {
		w := &lateServer{newWaitServer(t)}
		first := job("first", structs.JobTypeService)
		w.register(first)
		w.placed(first)
		id := affLiveAllocs(t, w.s, first)[0].ID
		w.client(id, structs.AllocClientStatusRunning)
		testRegisterNode(t, w.s, mock.Node()) // where they go
		w.drain(spec)
		return w, first, id
	}

	for _, tc := range []struct {
		name string
		late func(first *structs.Job) []*structs.Job
	}{
		{"another job", func(*structs.Job) []*structs.Job { return []*structs.Job{job("b", structs.JobTypeService)} }},
		{"a batch job", func(*structs.Job) []*structs.Job { return []*structs.Job{job("b", structs.JobTypeBatch)} }},
		{"the job that is there", func(first *structs.Job) []*structs.Job { return []*structs.Job{first} }},
		{"several", func(first *structs.Job) []*structs.Job {
			b := job("b", structs.JobTypeService)
			return []*structs.Job{b, first, b, job("c", structs.JobTypeBatch)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			w, first, id := setup(t, structs.DrainSpec{})
			var late []string
			for _, j := range tc.late(first) {
				late = append(late, w.late(j))
			}
			for _, id := range append([]string{id}, late...) {
				w.stopped(id)
			}
			w.client(id, structs.AllocClientStatusComplete)
			for _, id := range late {
				time.Sleep(200 * time.Millisecond)
				must.True(t, w.drains(), must.Sprint("the drain ended before its last allocation"))
				w.client(id, structs.AllocClientStatusComplete)
			}
			w.drained()
		})
	}

	// It comes when no allocation of its job is left that the drain waits for
	t.Run("after the end of its job", func(t *testing.T) {
		ci.Parallel(t)
		w, first, id := setup(t, structs.DrainSpec{})
		hold := w.late(job("hold", structs.JobTypeService))
		w.stopped(id)
		w.client(id, structs.AllocClientStatusComplete)
		time.Sleep(500 * time.Millisecond)
		late := w.late(first)
		w.stopped(late)
		w.stopped(hold)
		w.client(hold, structs.AllocClientStatusComplete)
		time.Sleep(200 * time.Millisecond)
		must.True(t, w.drains())
		w.client(late, structs.AllocClientStatusComplete)
		w.drained()
	})

	// The next leader starts from the state
	t.Run("a new leader", func(t *testing.T) {
		ci.Parallel(t)
		w, _, id := setup(t, structs.DrainSpec{})
		w.s.nodeDrainer.SetEnabled(false, nil)
		before := w.late(job("b", structs.JobTypeService))
		w.s.nodeDrainer.SetEnabled(true, w.s.State())
		after := w.late(job("c", structs.JobTypeService))
		for _, id := range []string{id, before, after} {
			w.stopped(id)
			must.True(t, w.drains())
			w.client(id, structs.AllocClientStatusComplete)
		}
		w.drained()
	})

	t.Run("deadline", func(t *testing.T) {
		ci.Parallel(t)
		w, _, id := setup(t, structs.DrainSpec{Deadline: 4 * time.Second})
		late := w.late(job("b", structs.JobTypeService))
		w.stopped(late)
		w.stopped(id)
		w.drained()
	})

	// A system job stays with -ignore-system, and is stopped at the end without
	for _, ignore := range []bool{true, false} {
		t.Run(map[bool]string{true: "system ignored", false: "system"}[ignore], func(t *testing.T) {
			ci.Parallel(t)
			w, _, id := setup(t, structs.DrainSpec{IgnoreSystemJobs: ignore})
			system := w.late(job("system", structs.JobTypeSystem))
			late := w.late(job("b", structs.JobTypeService))
			w.stopped(id)
			w.client(id, structs.AllocClientStatusComplete)
			w.stopped(late)
			w.client(late, structs.AllocClientStatusComplete)
			w.drained()
			if !ignore {
				w.stopped(system)
				return
			}
			time.Sleep(time.Second)
			must.Eq(t, structs.AllocDesiredStatusRun, w.alloc(system).DesiredStatus)
		})
	}
}
