// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// gateHarness stores five nodes and version 0 of a job of three running,
// healthy allocations, and returns them. mutate, when given, changes the
// allocations before they are stored.
func gateHarness(t *testing.T, mutate ...func([]*structs.Allocation)) (*Harness, []*structs.Node, *structs.Job, []*structs.Allocation) {
	t.Helper()
	h := NewHarness(t)
	var nodes []*structs.Node
	for range 5 {
		n := mock.Node()
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		nodes = append(nodes, n)
	}
	job := mock.Job()
	job.Gate = &structs.JobGate{Approval: true}
	tg := job.TaskGroups[0]
	tg.Count = 3
	tg.Update = &structs.UpdateStrategy{
		MaxParallel:      1,
		HealthCheck:      structs.UpdateStrategyHealthCheck_Checks,
		MinHealthyTime:   10 * time.Second,
		HealthyDeadline:  5 * time.Minute,
		ProgressDeadline: 10 * time.Minute,
	}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	job, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)

	var allocs []*structs.Allocation
	for i := range 3 {
		a := mock.Alloc()
		a.Job, a.JobID, a.NodeID = job, job.ID, nodes[i].ID
		a.Name = structs.AllocName(job.ID, "web", uint(i))
		a.ClientStatus = structs.AllocClientStatusRunning
		a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
		allocs = append(allocs, a)
	}
	for _, m := range mutate {
		m(allocs)
	}
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
	return h, nodes, job, allocs
}

// gatedUpdate registers the next version of job, changed by change and
// marked gated, and returns it.
func gatedUpdate(t *testing.T, h *Harness, job *structs.Job, change func(*structs.Job)) *structs.Job {
	t.Helper()
	next := job.Copy()
	change(next)
	next.Gated = true
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	next, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	return next
}

func destructiveChange(j *structs.Job) {
	j.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
}

// A gated version gets a pending deployment with a gate, and nothing of it
// is placed, stopped or updated, also not in the evaluations after the
// first.
func TestServiceSched_Gate_HoldsVersion(t *testing.T) {
	ci.Parallel(t)
	h, _, job, _ := gateHarness(t)
	v1 := gatedUpdate(t, h, job, destructiveChange)

	before := time.Now().UnixNano()
	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	d := plan.Deployment
	must.NotNil(t, d)
	must.Eq(t, structs.DeploymentStatusPending, d.Status)
	must.Eq(t, structs.DeploymentStatusDescriptionWaitingForApproval, d.StatusDescription)
	must.NotNil(t, d.Gate)
	must.Eq(t, "", d.Gate.Decision)
	must.GreaterEq(t, before, d.Gate.WaitingSince)
	must.Eq(t, v1.Version, d.JobVersion)
	must.MapContainsKey(t, d.TaskGroups, "web")
	must.Eq(t, 3, d.TaskGroups["web"].DesiredTotal)
	must.Len(t, 0, placedAllocs(plan))
	must.MapEmpty(t, plan.NodeUpdate)

	// The next evaluation finds the deployment waiting and holds too.
	plan = replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	if plan != nil {
		must.Nil(t, plan.Deployment)
		must.Len(t, 0, placedAllocs(plan))
		must.MapEmpty(t, plan.NodeUpdate)
		must.Len(t, 0, plan.DeploymentUpdates)
	}
	stored, err := h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.True(t, stored.WaitsForApproval())
}

// Once approved (running), the gated version rolls out as usual.
func TestServiceSched_Gate_ApprovedRollsOut(t *testing.T) {
	ci.Parallel(t)
	h, _, job, _ := gateHarness(t)
	v1 := gatedUpdate(t, h, job, destructiveChange)
	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	d := plan.Deployment

	must.NoError(t, h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, h.NextIndex(), &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusRunning,
			StatusDescription: structs.DeploymentStatusDescriptionRunning,
			Gate:              &structs.DeploymentGate{WaitingSince: d.Gate.WaitingSince, Decision: structs.DeploymentGateApproved},
		},
	}))
	plan = replProcess(t, h, v1, structs.EvalTriggerDeploymentWatcher)
	must.NotNil(t, plan)
	placed := placedAllocs(plan)
	must.Len(t, 1, placed, must.Sprint("max_parallel 1 of the new version"))
	must.Eq(t, v1.Version, placed[0].Job.Version)
	must.Eq(t, d.ID, placed[0].DeploymentID)
}

// An ungated version behaves as before: a running deployment, and the
// rollout starts at once.
func TestServiceSched_Gate_UngatedVersion(t *testing.T) {
	ci.Parallel(t)
	h, _, job, _ := gateHarness(t)
	v1 := job.Copy()
	destructiveChange(v1)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, v1))
	v1, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.False(t, v1.Gated)

	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	must.NotNil(t, plan.Deployment)
	must.Eq(t, structs.DeploymentStatusRunning, plan.Deployment.Status)
	must.Nil(t, plan.Deployment.Gate)
	must.Len(t, 1, placedAllocs(plan))
}

// The first version of a gated job places nothing either.
func TestServiceSched_Gate_FirstVersion(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	for range 3 {
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), mock.Node()))
	}
	job := mock.Job()
	job.Gate = &structs.JobGate{Approval: true}
	job.Gated = true
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

	plan := replProcess(t, h, job, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	must.NotNil(t, plan.Deployment)
	must.True(t, plan.Deployment.WaitsForApproval())
	must.Len(t, 0, placedAllocs(plan))
}

// A lower count and an in-place change are not applied before the approval
// either, and the in-place change still makes the version one with a
// deployment.
func TestServiceSched_Gate_NoStopNoInplace(t *testing.T) {
	ci.Parallel(t)
	h, _, job, _ := gateHarness(t)
	v1 := gatedUpdate(t, h, job, func(j *structs.Job) {
		j.TaskGroups[0].Count = 1
		j.TaskGroups[0].Update.MaxParallel = 2 // an in-place change
	})

	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	must.NotNil(t, plan.Deployment)
	must.True(t, plan.Deployment.WaitsForApproval())
	must.Len(t, 0, placedAllocs(plan), must.Sprint("no in-place update and no placement"))
	must.MapEmpty(t, plan.NodeUpdate, must.Sprint("no allocation is stopped"))
}

// A version without a deployment and without any gate, in it or in the
// version before it, goes through as before: here the group has no update
// strategy, so the change is applied at once. (A gated version always has
// an update strategy in every group: Job.Register refuses it otherwise,
// review finding I3.)
func TestServiceSched_Gate_NoDeploymentNotHeld(t *testing.T) {
	ci.Parallel(t)
	h, _, job, _ := gateHarness(t)
	v1 := job.Copy()
	destructiveChange(v1)
	v1.Gate = nil
	v1.TaskGroups[0].Update = nil
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, v1))
	v1, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.False(t, v1.Gated)

	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	must.Nil(t, plan.Deployment)
	must.Len(t, 3, placedAllocs(plan))
}

// Review finding C1: a gated version that lowers the count holds the stops,
// but its deployment counts only the new count, so after the approval it
// completes.
func TestServiceSched_Gate_ApprovedLowerCountCompletes(t *testing.T) {
	ci.Parallel(t)
	h, _, job, _ := gateHarness(t)
	v1 := gatedUpdate(t, h, job, func(j *structs.Job) {
		destructiveChange(j)
		j.TaskGroups[0].Count = 1
	})

	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	d := plan.Deployment
	must.True(t, d.WaitsForApproval())
	must.MapEmpty(t, plan.NodeUpdate, must.Sprint("the lower count is held"))
	must.Eq(t, 1, d.TaskGroups["web"].DesiredTotal, must.Sprint("the deployment counts the new count"))

	must.NoError(t, h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, h.NextIndex(), &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusRunning,
			StatusDescription: structs.DeploymentStatusDescriptionRunning,
			Gate:              &structs.DeploymentGate{WaitingSince: d.Gate.WaitingSince, Decision: structs.DeploymentGateApproved},
		},
	}))
	plan = replProcess(t, h, v1, structs.EvalTriggerDeploymentWatcher)
	must.NotNil(t, plan)
	placed := placedAllocs(plan)
	must.Len(t, 1, placed)
	stopped := 0
	for _, list := range plan.NodeUpdate {
		stopped += len(list)
	}
	must.Eq(t, 3, stopped, must.Sprint("two above the count and the one the new version replaces"))

	replHealthy(t, h, d.ID, placed[0].ID)
	plan = replProcess(t, h, v1, structs.EvalTriggerDeploymentWatcher)
	must.NotNil(t, plan)
	must.Len(t, 1, plan.DeploymentUpdates)
	must.Eq(t, structs.DeploymentStatusSuccessful, plan.DeploymentUpdates[0].Status)
}

// A failed and a lost allocation while the gate is closed are replaced, as
// a paused deployment replaces them, but with the version they ran and
// outside the gated deployment: the previous version keeps running. The
// failed one is replaced by the evaluation that creates the gated
// deployment, the lost one by an evaluation while the deployment waits.
func TestServiceSched_Gate_LostAndFailedKeepVersion(t *testing.T) {
	ci.Parallel(t)
	// web[1] failed and may be rescheduled.
	h, _, job, allocs := gateHarness(t, func(allocs []*structs.Allocation) {
		failed := allocs[1]
		failed.ClientStatus = structs.AllocClientStatusFailed
		failed.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(false)}
		failed.DesiredTransition.Reschedule = pointer.Of(true)
		failed.TaskStates = map[string]*structs.TaskState{"web": {
			State: structs.TaskStateDead, Failed: true,
			StartedAt:  time.Now().Add(-time.Hour),
			FinishedAt: time.Now().Add(-10 * time.Second),
		}}
	})
	failed, lost := allocs[1], allocs[2]
	v1 := gatedUpdate(t, h, job, destructiveChange)

	checkReplacement := func(plan *structs.Plan, prev string) {
		t.Helper()
		placed := placedAllocs(plan)
		must.Len(t, 1, placed)
		a := placed[0]
		must.Eq(t, prev, a.PreviousAllocation)
		must.Eq(t, job.Version, a.Job.Version, must.Sprint("the replacement keeps the version it replaces"))
		must.Eq(t, "", a.DeploymentID, must.Sprint("the replacement is outside the gated deployment"))
	}

	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	d := plan.Deployment
	must.NotNil(t, d)
	must.True(t, d.WaitsForApproval())
	checkReplacement(plan, failed.ID)

	// web[2]'s node goes down.
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), lost.NodeID,
		structs.NodeStatusDown, time.Now().UnixNano(), nil))
	plan = replProcess(t, h, v1, structs.EvalTriggerNodeUpdate)
	must.NotNil(t, plan)
	must.Nil(t, plan.Deployment)
	checkReplacement(plan, lost.ID)

	stored, err := h.State.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.True(t, stored.WaitsForApproval())
}

// A newer version replaces the waiting one: the pending deployment is
// cancelled, and the newer gated version gets its own.
func TestServiceSched_Gate_NewerVersionCancels(t *testing.T) {
	ci.Parallel(t)
	h, _, job, _ := gateHarness(t)
	v1 := gatedUpdate(t, h, job, destructiveChange)
	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	first := plan.Deployment

	v2 := gatedUpdate(t, h, v1, func(j *structs.Job) {
		j.TaskGroups[0].Tasks[0].Config["command"] = "/bin/third"
	})
	plan = replProcess(t, h, v2, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	must.Len(t, 1, plan.DeploymentUpdates)
	must.Eq(t, first.ID, plan.DeploymentUpdates[0].DeploymentID)
	must.Eq(t, structs.DeploymentStatusCancelled, plan.DeploymentUpdates[0].Status)
	must.NotNil(t, plan.Deployment)
	must.True(t, plan.Deployment.WaitsForApproval())
	must.Eq(t, v2.Version, plan.Deployment.JobVersion)
	must.Len(t, 0, placedAllocs(plan))
}

// Scaling is not gated: a scaling of a gated version whose deployment
// succeeded keeps the version and places without a deployment.
func TestServiceSched_Gate_ScaleNotGated(t *testing.T) {
	ci.Parallel(t)
	h, _, job, _ := gateHarness(t)
	v1 := gatedUpdate(t, h, job, destructiveChange)
	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	d := plan.Deployment
	approveGate(t, h, d)
	must.NoError(t, h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, h.NextIndex(), &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{DeploymentID: d.ID, Status: structs.DeploymentStatusSuccessful},
	}))
	// The version runs: replace the allocations with ones of it.
	allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	var current []*structs.Allocation
	for _, a := range allocs {
		a = a.Copy()
		a.Job = v1
		current = append(current, a)
	}
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), current))

	scaled, err := h.State.ScaleJob(structs.MsgTypeTestSetup, h.NextIndex(), job.Namespace, job.ID, "web", 5, 0)
	must.NoError(t, err)
	must.Eq(t, v1.Version, scaled.Version)
	plan = replProcess(t, h, scaled, structs.EvalTriggerScaling)
	must.NotNil(t, plan)
	must.Nil(t, plan.Deployment)
	must.Len(t, 2, placedAllocs(plan))
}

// Review finding I1: once its gate is approved, the version is not gated
// again, also after its allocations and its deployment were collected and
// it is scaled up from zero.
func TestServiceSched_Gate_ApprovedNotHeldAfterGC(t *testing.T) {
	ci.Parallel(t)
	h, _, job, allocs := gateHarness(t)
	v1 := gatedUpdate(t, h, job, destructiveChange)
	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	d := plan.Deployment

	// The approval, as Deployment.Run writes it, then the deployment
	// succeeds.
	must.NoError(t, h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, h.NextIndex(), &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusRunning,
			Gate: &structs.DeploymentGate{WaitingSince: d.Gate.WaitingSince, Decision: structs.DeploymentGateApproved},
		},
	}))
	must.NoError(t, h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, h.NextIndex(), &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{DeploymentID: d.ID, Status: structs.DeploymentStatusSuccessful},
	}))
	cur, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.False(t, cur.Gated, must.Sprint("the approval consumes the mark"))
	must.Eq(t, v1.Version, cur.Version)

	// Scaled to zero, collected, scaled up again.
	var ids []string
	for _, a := range allocs {
		ids = append(ids, a.ID)
	}
	must.NoError(t, h.State.DeleteEval(h.NextIndex(), nil, ids, false))
	must.NoError(t, h.State.DeleteDeployment(h.NextIndex(), []string{d.ID}))
	scaled, err := h.State.ScaleJob(structs.MsgTypeTestSetup, h.NextIndex(), job.Namespace, job.ID, "web", 3, 0)
	must.NoError(t, err)
	plan = replProcess(t, h, scaled, structs.EvalTriggerScaling)
	must.NotNil(t, plan)
	if plan.Deployment != nil {
		must.Nil(t, plan.Deployment.Gate, must.Sprint("no gated deployment for a scaling"))
		must.Eq(t, structs.DeploymentStatusRunning, plan.Deployment.Status)
	}
	must.Len(t, 3, placedAllocs(plan))
}

// approveGate writes the approval of the deployment d, as Deployment.Run
// does.
func approveGate(t *testing.T, h *Harness, d *structs.Deployment) {
	t.Helper()
	must.NoError(t, h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, h.NextIndex(), &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusRunning,
			StatusDescription: structs.DeploymentStatusDescriptionRunning,
			Gate:              &structs.DeploymentGate{WaitingSince: d.Gate.WaitingSince, Decision: structs.DeploymentGateApproved},
		},
	}))
}

// Re-review finding N1: a gated change to count 0 waits for approval and
// stops nothing before it, though its deployment has nothing to place; after
// the approval the stops are made and the deployment completes.
func TestServiceSched_Gate_CountToZeroHeld(t *testing.T) {
	ci.Parallel(t)
	h, _, job, _ := gateHarness(t)
	v1 := gatedUpdate(t, h, job, func(j *structs.Job) {
		destructiveChange(j)
		j.TaskGroups[0].Count = 0
	})

	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	d := plan.Deployment
	must.NotNil(t, d, must.Sprint("a change to count 0 waits for approval"))
	must.True(t, d.WaitsForApproval())
	must.MapEmpty(t, plan.NodeUpdate, must.Sprint("nothing is stopped before the approval"))

	approveGate(t, h, d)
	plan = replProcess(t, h, v1, structs.EvalTriggerDeploymentWatcher)
	must.NotNil(t, plan)
	stopped := 0
	for _, list := range plan.NodeUpdate {
		stopped += len(list)
	}
	must.Eq(t, 3, stopped)

	// The deployment has nothing to place: it completes with the stops,
	// or in the evaluation after them.
	updates := plan.DeploymentUpdates
	if len(updates) == 0 {
		plan = replProcess(t, h, v1, structs.EvalTriggerDeploymentWatcher)
		must.NotNil(t, plan)
		updates = plan.DeploymentUpdates
	}
	must.Len(t, 1, updates)
	must.Eq(t, structs.DeploymentStatusSuccessful, updates[0].Status)
}

// Re-review finding N1: a gated version that changes no allocation (count 0
// and nothing running) has nothing to hold; a scaling of it keeps the mark,
// so the scale up waits for approval.
func TestServiceSched_Gate_NothingToHoldThenScaleUp(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	for range 3 {
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), mock.Node()))
	}
	job := mock.Job()
	job.Gate = &structs.JobGate{Approval: true}
	job.Gated = true
	job.TaskGroups[0].Count = 0
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	job, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)

	plan := replProcess(t, h, job, structs.EvalTriggerJobRegister)
	if plan != nil {
		must.Nil(t, plan.Deployment)
		must.Len(t, 0, placedAllocs(plan))
	}

	scaled, err := h.State.ScaleJob(structs.MsgTypeTestSetup, h.NextIndex(), job.Namespace, job.ID, "web", 2, 0)
	must.NoError(t, err)
	must.True(t, scaled.Gated, must.Sprint("the scaled version keeps the mark"))
	plan = replProcess(t, h, scaled, structs.EvalTriggerScaling)
	must.NotNil(t, plan)
	must.NotNil(t, plan.Deployment)
	must.True(t, plan.Deployment.WaitsForApproval())
	must.Len(t, 0, placedAllocs(plan))
}

// Re-review finding N3: while a gated version that lowers the count waits,
// an allocation on a draining node is migrated with the version it runs; the
// held stops are taken from the other allocations.
func TestServiceSched_Gate_MigrationNotHeld(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job, allocs := gateHarness(t)
	v1 := gatedUpdate(t, h, job, func(j *structs.Job) {
		destructiveChange(j)
		j.TaskGroups[0].Count = 1
	})
	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	must.True(t, plan.Deployment.WaitsForApproval())

	// web[2]'s node drains.
	draining := nodes[2].Copy()
	draining.DrainStrategy = mock.DrainNode().DrainStrategy
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), draining))
	moving := allocs[2]
	must.NoError(t, h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, h.NextIndex(),
		map[string]*structs.DesiredTransition{moving.ID: {Migrate: pointer.Of(true)}}, nil))

	plan = replProcess(t, h, v1, structs.EvalTriggerNodeUpdate)
	must.NotNil(t, plan)
	placed := placedAllocs(plan)
	must.Len(t, 1, placed, must.Sprint("the draining allocation is migrated"))
	must.Eq(t, moving.ID, placed[0].PreviousAllocation)
	must.Eq(t, job.Version, placed[0].Job.Version)
	stopped := 0
	for _, list := range plan.NodeUpdate {
		for _, a := range list {
			must.Eq(t, moving.ID, a.ID, must.Sprint("only the migrated allocation is stopped"))
			stopped++
		}
	}
	must.Eq(t, 1, stopped)
}

// Re-review finding R6: an allocation migrated off a draining node while the
// gate held still needs the update of the version after the approval, so
// the deployment counts it: it does not succeed before every allocation of
// the version is placed.
func TestServiceSched_Gate_MigratedDuringHoldCounted(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job, allocs := gateHarness(t)

	// web[2]'s node drains before the gated version is evaluated.
	draining := nodes[2].Copy()
	draining.DrainStrategy = mock.DrainNode().DrainStrategy
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), draining))
	must.NoError(t, h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, h.NextIndex(),
		map[string]*structs.DesiredTransition{allocs[2].ID: {Migrate: pointer.Of(true)}}, nil))

	v1 := gatedUpdate(t, h, job, destructiveChange)
	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	d := plan.Deployment
	must.True(t, d.WaitsForApproval())
	placed := placedAllocs(plan)
	must.Len(t, 1, placed, must.Sprint("the draining allocation moves with its version"))
	must.Eq(t, job.Version, placed[0].Job.Version)
	must.Eq(t, 3, d.TaskGroups["web"].DesiredTotal, must.Sprint("the migrated allocation needs the update too"))
}

// gateCase is a state of a job at the first evaluation of its next version,
// which is gated.
type gateCase struct {
	name string

	// setup changes version 0 of the job, a group web of one allocation.
	setup func(*structs.Job)

	// allocs changes the running, healthy allocations of version 0 before
	// they are stored; they are named by their group and index, as web[0].
	allocs func(map[string]*structs.Allocation)

	// drain, down and disconnect name the allocations that migrate off a
	// draining node, and those whose node is down or disconnected.
	drain, down, disconnect []string

	// change makes the gated version, destructiveChange when nil.
	change func(*structs.Job)

	// replaced and stopped name the allocations that get a replacement and
	// that are stopped while the version waits.
	replaced, stopped []string
}

// gateCaseHarness stores the state of c and returns the harness, version 0
// of the job and its allocations by name. Every allocation has a node of its
// own; more nodes are free.
func gateCaseHarness(t *testing.T, c gateCase) (*Harness, *structs.Job, map[string]*structs.Allocation) {
	t.Helper()
	h := NewHarness(t)
	job := mock.Job()
	job.Gate = &structs.JobGate{Approval: true}
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	if c.setup != nil {
		c.setup(job)
	}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	job, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)

	allocs := make(map[string]*structs.Allocation)
	var stored []*structs.Allocation
	for _, tg := range job.TaskGroups {
		for i := range tg.Count {
			n := mock.Node()
			must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
			a := mock.Alloc()
			a.Job, a.JobID, a.TaskGroup, a.NodeID = job, job.ID, tg.Name, n.ID
			a.Name = structs.AllocName(job.ID, tg.Name, uint(i))
			a.ClientStatus = structs.AllocClientStatusRunning
			a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
			allocs[gateAllocName(a)] = a
			stored = append(stored, a)
		}
	}
	for range 4 {
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), mock.Node()))
	}
	if c.allocs != nil {
		c.allocs(allocs)
	}
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), stored))

	for _, name := range c.drain {
		gateDrain(t, h, allocs[name])
	}
	for _, name := range c.down {
		gateNodeStatus(t, h, allocs[name], structs.NodeStatusDown)
	}
	for _, name := range c.disconnect {
		gateNodeStatus(t, h, allocs[name], structs.NodeStatusDisconnected)
	}
	return h, job, allocs
}

// gateAllocName returns the name of an allocation without its job: web[0].
func gateAllocName(a *structs.Allocation) string {
	return a.Name[len(a.JobID)+1:]
}

// gateDrain drains the node of a and marks a to migrate, as the drainer
// does.
func gateDrain(t *testing.T, h *Harness, a *structs.Allocation) {
	t.Helper()
	must.NoError(t, h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, h.NextIndex(), a.NodeID,
		mock.DrainNode().DrainStrategy, false, time.Now().UnixNano(), nil, nil, ""))
	gateMigrate(t, h, a)
}

// gateMigrate marks a to migrate, as the drainer and an allocation stop do.
func gateMigrate(t *testing.T, h *Harness, a *structs.Allocation) {
	t.Helper()
	must.NoError(t, h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, h.NextIndex(),
		map[string]*structs.DesiredTransition{a.ID: {Migrate: pointer.Of(true)}}, nil))
}

func gateNodeStatus(t *testing.T, h *Harness, a *structs.Allocation, status string) {
	t.Helper()
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), a.NodeID,
		status, time.Now().UnixNano(), nil))
}

// gateFailed makes a an allocation that failed at finished.
func gateFailed(a *structs.Allocation, finished time.Time) {
	a.ClientStatus = structs.AllocClientStatusFailed
	a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(false)}
	a.TaskStates = map[string]*structs.TaskState{"web": {
		State: structs.TaskStateDead, Failed: true,
		StartedAt: finished.Add(-time.Hour), FinishedAt: finished,
	}}
}

// gateDisconnected records in a that its client was disconnected for a
// minute.
func gateDisconnected(a *structs.Allocation) {
	a.AllocStates = []*structs.AllocState{{
		Field: structs.AllocStateFieldClientStatus,
		Value: structs.AllocClientStatusUnknown,
		Time:  time.Now().Add(-time.Minute),
	}}
}

// checkGateHeld checks that plan does nothing of a gated version: every
// allocation it places replaces one of allocs and runs the job of that one,
// outside the deployment, and only the named ones are replaced.
func checkGateHeld(t *testing.T, h *Harness, plan *structs.Plan, allocs map[string]*structs.Allocation, replaced []string) {
	t.Helper()
	byID := make(map[string]*structs.Allocation, len(allocs))
	for _, a := range allocs {
		byID[a.ID] = a
	}
	got := []string{}
	for _, a := range placedAllocs(plan) {
		if old, ok := byID[a.ID]; ok {
			must.Eq(t, old.Job.JobModifyIndex, a.Job.JobModifyIndex,
				must.Sprintf("the version of %s is changed", gateAllocName(a)))
			continue
		}
		prev := byID[a.PreviousAllocation]
		must.NotNil(t, prev, must.Sprintf("%s is placed and replaces nothing", gateAllocName(a)))
		must.Eq(t, prev.Job.JobModifyIndex, a.Job.JobModifyIndex,
			must.Sprintf("the replacement of %s runs another version", gateAllocName(prev)))
		must.Eq(t, prev.Job.CreateIndex, a.Job.CreateIndex)
		must.Eq(t, "", a.DeploymentID, must.Sprint("the replacement is outside the deployment"))
		node, err := h.State.NodeByID(nil, a.NodeID)
		must.NoError(t, err)
		must.True(t, node.Ready(), must.Sprintf("the replacement of %s is on a node that takes none", gateAllocName(prev)))
		got = append(got, gateAllocName(prev))
	}
	must.SliceContainsAll(t, got, replaced, must.Sprintf("replaced: %v", got))
}

// gateStopped returns the names of the allocations plan stops.
func gateStopped(plan *structs.Plan) []string {
	stopped := []string{}
	for _, list := range plan.NodeUpdate {
		for _, a := range list {
			stopped = append(stopped, gateAllocName(a))
		}
	}
	return stopped
}

// The first evaluation of a gated version creates the deployment that waits
// and nothing of the version is placed, whatever state the allocations of
// the version before are in. What must be replaced in the meantime keeps the
// version it ran.
func TestServiceSched_Gate_FirstEvaluation(t *testing.T) {
	ci.Parallel(t)

	count := func(n int) func(*structs.Job) {
		return func(j *structs.Job) { j.TaskGroups[0].Count = n }
	}
	groupAPI := func(n int) func(*structs.Job) {
		return func(j *structs.Job) {
			tg := j.TaskGroups[0].Copy()
			tg.Name, tg.Count = "api", n
			j.TaskGroups = append(j.TaskGroups, tg)
		}
	}
	all := func(changes ...func(*structs.Job)) func(*structs.Job) {
		return func(j *structs.Job) {
			for _, change := range changes {
				change(j)
			}
		}
	}
	inplaceChange := func(j *structs.Job) { j.Priority++ }
	canary := func(j *structs.Job) { j.TaskGroups[0].Update.Canary = 1 }
	keepsDisconnected := func(d time.Duration) func(*structs.Job) {
		return func(j *structs.Job) { j.TaskGroups[0].MaxClientDisconnect = pointer.Of(d) }
	}
	rescheduleAfter := func(d time.Duration) func(*structs.Job) {
		return func(j *structs.Job) {
			j.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{
				Unlimited: true, Delay: d, DelayFunction: "constant", MaxDelay: time.Hour,
			}
		}
	}
	failed := func(names ...string) func(map[string]*structs.Allocation) {
		return func(allocs map[string]*structs.Allocation) {
			for _, name := range names {
				gateFailed(allocs[name], time.Now().Add(-10*time.Second))
			}
		}
	}
	unknown := func(allocs map[string]*structs.Allocation) {
		gateDisconnected(allocs["web[0]"])
		allocs["web[0]"].ClientStatus = structs.AllocClientStatusUnknown
	}
	reconnecting := func(allocs map[string]*structs.Allocation) {
		gateDisconnected(allocs["web[0]"])
	}

	web0 := []string{"web[0]"}
	web01 := []string{"web[0]", "web[1]"}
	web012 := []string{"web[0]", "web[1]", "web[2]"}

	cases := []gateCase{
		{name: "running"},
		{name: "running, count to 0", change: count(0)},
		{name: "count 0 before", setup: count(0), change: count(2)},

		{name: "migrating", drain: web0, replaced: web0, stopped: web0},
		{name: "migrating, in-place change", drain: web0, change: inplaceChange, replaced: web0, stopped: web0},
		{name: "all migrating", setup: count(3), drain: web012, replaced: web012, stopped: web012},
		{name: "some migrating", setup: count(3), drain: web0, replaced: web0, stopped: web0},
		{name: "migrating, scale up", drain: web0, change: all(destructiveChange, count(3)), replaced: web0, stopped: web0},
		{name: "migrating, scale up only", drain: web0, change: count(3), replaced: web0, stopped: web0},
		{name: "all migrating, scale down", setup: count(3), drain: web012, change: all(destructiveChange, count(1)), replaced: web012, stopped: web012},
		{name: "migrating, count to 0", drain: web0, change: count(0), replaced: web0, stopped: web0},
		{name: "migrating, canary", setup: canary, drain: web0, replaced: web0, stopped: web0},
		{name: "some migrating, canary", setup: all(count(3), canary), drain: web0, replaced: web0, stopped: web0},

		{name: "lost", down: web0, replaced: web0, stopped: web0},
		{name: "lost, in-place change", down: web0, change: inplaceChange, replaced: web0, stopped: web0},
		{name: "lost and migrating", setup: count(2), drain: web0, down: []string{"web[1]"}, replaced: web01, stopped: web01},
		{name: "node disconnected, no max_client_disconnect", disconnect: web0, replaced: web0, stopped: web0},

		{name: "failed", allocs: failed("web[0]"), replaced: web0, stopped: web0},
		{name: "failed, in-place change", allocs: failed("web[0]"), change: inplaceChange, replaced: web0, stopped: web0},
		{name: "failed and migrating", setup: count(2), allocs: failed("web[1]"), drain: web0, replaced: web01, stopped: web01},
		{name: "failed, rescheduled later", setup: rescheduleAfter(10 * time.Minute), allocs: failed("web[0]")},

		{name: "disconnecting, replaced later", setup: all(keepsDisconnected(time.Hour), rescheduleAfter(10*time.Minute)), disconnect: web0},
		{name: "disconnecting, replaced now", setup: all(keepsDisconnected(time.Hour), rescheduleAfter(0)), disconnect: web0, replaced: web0},
		{name: "disconnecting, replaced now, scale down", setup: all(count(3), keepsDisconnected(time.Hour), rescheduleAfter(0)), disconnect: []string{"web[2]"}, change: count(1), replaced: []string{"web[2]"}},
		{name: "all disconnecting, replaced now, scale down", setup: all(count(3), keepsDisconnected(time.Hour), rescheduleAfter(0)), disconnect: web012, change: all(destructiveChange, count(1)), replaced: web012},
		{name: "disconnected", setup: all(keepsDisconnected(time.Hour), rescheduleAfter(10*time.Minute)), allocs: unknown, disconnect: web0},
		{name: "disconnected, expired", setup: keepsDisconnected(time.Second), allocs: unknown, disconnect: web0, replaced: web0, stopped: web0},
		{name: "reconnecting", setup: keepsDisconnected(time.Hour), allocs: reconnecting},
		{name: "reconnecting, in-place change", setup: keepsDisconnected(time.Hour), allocs: reconnecting, change: inplaceChange},

		{name: "stopped", allocs: func(allocs map[string]*structs.Allocation) {
			allocs["web[0]"].DesiredStatus = structs.AllocDesiredStatusStop
			allocs["web[0]"].ClientStatus = structs.AllocClientStatusComplete
		}},

		{name: "migrating, another group with count 0", setup: groupAPI(0), drain: web0, replaced: web0, stopped: web0},
		{name: "migrating, another group changes", setup: groupAPI(1), drain: web0, change: func(j *structs.Job) {
			j.TaskGroups[1].Tasks[0].Config["command"] = "/bin/other"
		}, replaced: web0, stopped: web0},
		{name: "migrating, another group lost", setup: groupAPI(1), drain: web0, down: []string{"api[0]"},
			change:   inplaceChange,
			replaced: []string{"web[0]", "api[0]"}, stopped: []string{"web[0]", "api[0]"}},
		{name: "migrating, another group removed", setup: groupAPI(1), drain: web0,
			change:   func(j *structs.Job) { j.TaskGroups = j.TaskGroups[:1] },
			replaced: web0, stopped: web0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ci.Parallel(t)
			if c.change == nil {
				c.change = destructiveChange
			}
			h, job, allocs := gateCaseHarness(t, c)
			v1 := gatedUpdate(t, h, job, c.change)

			plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
			must.NotNil(t, plan)
			must.NotNil(t, plan.Deployment, must.Sprint("no deployment waits for approval"))
			must.True(t, plan.Deployment.WaitsForApproval())
			must.Eq(t, v1.Version, plan.Deployment.JobVersion)
			checkGateHeld(t, h, plan, allocs, c.replaced)
			stopped := gateStopped(plan)
			must.SliceContainsAll(t, stopped, c.stopped, must.Sprintf("stopped: %v", stopped))

			// Nothing is left to do while the version waits.
			plan = replProcess(t, h, v1, structs.EvalTriggerNodeUpdate)
			if plan != nil {
				must.Nil(t, plan.Deployment)
				must.Len(t, 0, plan.DeploymentUpdates)
				checkGateHeld(t, h, plan, allocs, nil)
			}
		})
	}
}

// web[2] is replaced while a version with a count of 1 waits, as its client is gone.
// After the approval one allocation of the new version runs, and web[2] waits for its
// client without a place.
func TestServiceSched_Gate_ApprovedAfterDisconnect(t *testing.T) {
	ci.Parallel(t)
	h, job, allocs := gateCaseHarness(t, gateCase{
		setup: func(j *structs.Job) {
			tg := j.TaskGroups[0]
			tg.Count, tg.MaxClientDisconnect = 3, pointer.Of(time.Hour)
			tg.ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, DelayFunction: "constant", MaxDelay: time.Hour}
		},
		disconnect: []string{"web[2]"},
	})
	v1 := gatedUpdate(t, h, job, func(j *structs.Job) {
		destructiveChange(j)
		j.TaskGroups[0].Count = 1
	})
	d := replProcess(t, h, v1, structs.EvalTriggerNodeUpdate).Deployment
	must.True(t, d.WaitsForApproval())
	must.NoError(t, h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, h.NextIndex(), &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusRunning,
			StatusDescription: structs.DeploymentStatusDescriptionRunning,
			Gate:              &structs.DeploymentGate{WaitingSince: d.Gate.WaitingSince, Decision: structs.DeploymentGateApproved},
		},
	}))
	for range 3 {
		plan := replProcess(t, h, v1, structs.EvalTriggerDeploymentWatcher)
		if plan == nil {
			break
		}
		for _, a := range placedAllocs(plan) {
			if a.DeploymentID == d.ID {
				replHealthy(t, h, d.ID, a.ID)
			}
		}
	}

	stored, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	var live []string
	for _, a := range stored {
		if a.TerminalStatus() {
			continue
		}
		if a.ID == allocs["web[2]"].ID {
			must.Eq(t, structs.AllocClientStatusUnknown, a.ClientStatus)
			continue
		}
		must.Eq(t, v1.Version, a.Job.Version)
		live = append(live, gateAllocName(a))
	}
	must.Eq(t, []string{"web[0]"}, live)
	latest, err := h.State.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.Eq(t, structs.DeploymentStatusSuccessful, latest.Status)
}

// An allocation stop marks the allocation to migrate without a drain: the
// allocation that replaces it is not the gated version either.
func TestServiceSched_Gate_AllocStop(t *testing.T) {
	ci.Parallel(t)
	h, job, allocs := gateCaseHarness(t, gateCase{})
	gateMigrate(t, h, allocs["web[0]"])
	v1 := gatedUpdate(t, h, job, destructiveChange)

	plan := replProcess(t, h, v1, structs.EvalTriggerAllocStop)
	must.NotNil(t, plan)
	must.NotNil(t, plan.Deployment)
	must.True(t, plan.Deployment.WaitsForApproval())
	checkGateHeld(t, h, plan, allocs, []string{"web[0]"})
}

// A job that is purged and registered again while an allocation of it still
// runs starts at version 0 again: the gated version 0 is told from the one
// before by its indexes, not by its number.
func TestServiceSched_Gate_PurgedAndRegistered(t *testing.T) {
	ci.Parallel(t)
	web0 := []string{"web[0]"}
	for _, c := range []gateCase{
		{name: "running"},
		{name: "migrating", drain: web0, replaced: web0},
		{name: "lost", down: web0, replaced: web0},
	} {
		t.Run(c.name, func(t *testing.T) {
			ci.Parallel(t)
			h, job, allocs := gateCaseHarness(t, c)
			must.NoError(t, h.State.DeleteJob(h.NextIndex(), job.Namespace, job.ID))
			again := gatedUpdate(t, h, job, destructiveChange)
			must.Eq(t, job.Version, again.Version)
			must.NotEq(t, job.CreateIndex, again.CreateIndex)

			plan := replProcess(t, h, again, structs.EvalTriggerJobRegister)
			must.NotNil(t, plan)
			must.NotNil(t, plan.Deployment)
			must.True(t, plan.Deployment.WaitsForApproval())
			checkGateHeld(t, h, plan, allocs, c.replaced)
		})
	}
}

// The evaluation that reschedules a failed allocation later, or gives up a
// disconnected one, runs while the version waits, or is the first that
// changes something: the replacement keeps the version it replaces.
func TestServiceSched_Gate_FollowupEvaluation(t *testing.T) {
	ci.Parallel(t)
	later := &structs.ReschedulePolicy{
		Unlimited: true, Delay: 10 * time.Minute, DelayFunction: "constant", MaxDelay: time.Hour,
	}
	failed := func(allocs map[string]*structs.Allocation) { gateFailed(allocs["web[0]"], time.Now()) }
	web0 := []string{"web[0]"}
	for _, c := range []struct {
		gateCase
		trigger string

		// firstHeld is whether the first evaluation creates the deployment
		// already; else the version changes nothing before the follow-up.
		firstHeld bool
	}{
		{
			gateCase: gateCase{
				name:   "failed",
				setup:  func(j *structs.Job) { j.TaskGroups[0].ReschedulePolicy = later },
				allocs: failed, change: destructiveChange,
			},
			trigger: structs.EvalTriggerRetryFailedAlloc, firstHeld: true,
		},
		{
			gateCase: gateCase{
				name:   "failed, in-place change",
				setup:  func(j *structs.Job) { j.TaskGroups[0].ReschedulePolicy = later },
				allocs: failed, change: func(j *structs.Job) { j.Priority++ },
			},
			trigger: structs.EvalTriggerRetryFailedAlloc,
		},
		{
			gateCase: gateCase{
				name: "disconnected",
				setup: func(j *structs.Job) {
					j.TaskGroups[0].MaxClientDisconnect = pointer.Of(time.Nanosecond)
					j.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 0}
				},
				disconnect: web0, change: destructiveChange,
			},
			trigger: structs.EvalTriggerMaxDisconnectTimeout, firstHeld: true,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			ci.Parallel(t)
			h, job, allocs := gateCaseHarness(t, c.gateCase)
			v1 := gatedUpdate(t, h, job, c.change)
			plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
			must.NotNil(t, plan)
			must.Eq(t, c.firstHeld, plan.Deployment.WaitsForApproval())
			checkGateHeld(t, h, plan, allocs, nil)

			var followup *structs.Evaluation
			for _, e := range h.CreateEvals {
				if e.TriggeredBy == c.trigger {
					followup = e
				}
			}
			must.NotNil(t, followup)
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{followup}))
			must.NoError(t, h.Process(NewServiceScheduler, followup))
			plan = h.Plans[len(h.Plans)-1]
			checkGateHeld(t, h, plan, allocs, web0)
			d, err := h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.NotNil(t, d)
			must.True(t, d.WaitsForApproval())
		})
	}
}

// After the approval the version replaces the allocations that were moved
// with the version before while it waited, and its deployment succeeds.
func TestServiceSched_Gate_ApprovedAfterMigration(t *testing.T) {
	ci.Parallel(t)
	web012 := []string{"web[0]", "web[1]", "web[2]"}
	h, job, allocs := gateCaseHarness(t, gateCase{
		setup: func(j *structs.Job) { j.TaskGroups[0].Count = 3 },
		drain: web012,
	})
	v1 := gatedUpdate(t, h, job, destructiveChange)
	plan := replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	must.NotNil(t, plan)
	d := plan.Deployment
	must.NotNil(t, d)
	checkGateHeld(t, h, plan, allocs, web012)

	approveGate(t, h, d)
	for range 3 {
		plan = replProcess(t, h, v1, structs.EvalTriggerDeploymentWatcher)
		must.NotNil(t, plan)
		placed := placedAllocs(plan)
		must.Len(t, 1, placed, must.Sprint("max_parallel 1 of the new version"))
		must.Eq(t, v1.Version, placed[0].Job.Version)
		must.Eq(t, d.ID, placed[0].DeploymentID)
		replHealthy(t, h, d.ID, placed[0].ID)
	}
	plan = replProcess(t, h, v1, structs.EvalTriggerDeploymentWatcher)
	must.NotNil(t, plan)
	must.Len(t, 1, plan.DeploymentUpdates)
	must.Eq(t, structs.DeploymentStatusSuccessful, plan.DeploymentUpdates[0].Status)
}

// An allocation of the version before that reconnects while a gated version
// waits is recorded as reconnected once, with the version it runs.
func TestServiceSched_Gate_ReconnectKeepsVersion(t *testing.T) {
	ci.Parallel(t)
	h, job, allocs := gateCaseHarness(t, gateCase{
		setup: func(j *structs.Job) { j.TaskGroups[0].MaxClientDisconnect = pointer.Of(time.Hour) },
		allocs: func(allocs map[string]*structs.Allocation) {
			gateDisconnected(allocs["web[0]"])
		},
	})
	v1 := gatedUpdate(t, h, job, destructiveChange)
	must.NotNil(t, replProcess(t, h, v1, structs.EvalTriggerReconnect))

	stored, err := h.State.AllocByID(nil, allocs["web[0]"].ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocDesiredStatusRun, stored.DesiredStatus)
	must.Eq(t, job.Version, stored.Job.Version)
	must.Eq(t, job.JobModifyIndex, stored.Job.JobModifyIndex)
	must.False(t, stored.NeedsToReconnect())
}

// Nothing of the old version runs when the new one begins to wait: all is lost, and no
// node has room. So its deployment starts without canaries. At the gate the old version
// is placed again, and the update needs a canary after all: the deployment waits for its
// promotion like any other, and the old version runs on until then.
func TestServiceSched_Gate_CanariesAfterNothingRan(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job, allocs := gateHarness(t)
	h.OptimizePlan(true)
	for _, a := range allocs {
		gateNodeStatus(t, h, a, structs.NodeStatusDown)
	}
	for _, n := range nodes[3:] {
		gateNodeStatus(t, h, &structs.Allocation{NodeID: n.ID}, structs.NodeStatusDown)
	}
	v1 := gatedUpdate(t, h, job, func(j *structs.Job) {
		destructiveChange(j)
		j.TaskGroups[0].Update.Canary = 1
	})
	replProcess(t, h, v1, structs.EvalTriggerJobRegister)
	group := func() (*structs.Deployment, *structs.DeploymentState) {
		d, err := h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.NotNil(t, d)
		return d, d.TaskGroups["web"]
	}
	d, _ := group()
	must.True(t, d.WaitsForApproval())
	must.Len(t, 0, rvLive(t, h, job)[job.Version])

	for _, n := range nodes {
		gateNodeStatus(t, h, &structs.Allocation{NodeID: n.ID}, structs.NodeStatusReady)
	}
	replProcess(t, h, v1, structs.EvalTriggerQueuedAllocs)
	must.Eq(t, map[uint64][]int{job.Version: {0, 1, 2}}, rvLive(t, h, job))

	approveGate(t, h, d)
	for range 3 {
		replProcess(t, h, v1, structs.EvalTriggerDeploymentWatcher)
		live := rvLive(t, h, job)
		must.Eq(t, []int{0, 1, 2}, live[job.Version])
		must.Len(t, 1, live[v1.Version])
		_, state := group()
		must.Eq(t, 1, state.DesiredCanaries)
		must.Len(t, 1, state.PlacedCanaries)
		must.False(t, state.Promoted)
	}
}
