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
