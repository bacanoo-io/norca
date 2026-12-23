// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func rv2Node(t *testing.T, h *Harness, id, status string) {
	t.Helper()
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), id, status, time.Now().UnixNano(), nil))
}

// rv2Register registers the next version of job and evaluates it.
func rv2Register(t *testing.T, h *Harness, job *structs.Job, gated bool, change func(*structs.Job)) *structs.Job {
	t.Helper()
	next := job.Copy()
	next.Gated = gated
	next.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": uuid.Generate()}
	if change != nil {
		change(next)
	}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	replProcess(t, h, next, structs.EvalTriggerJobRegister)
	return next
}

func rv2Scale(t *testing.T, h *Harness, job *structs.Job, count int) *structs.Job {
	t.Helper()
	job, err := h.State.ScaleJob(structs.MsgTypeTestSetup, h.NextIndex(), job.Namespace, job.ID, "web", count, time.Now().UnixNano())
	must.NoError(t, err)
	replProcess(t, h, job, structs.EvalTriggerScaling)
	return job
}

// rv2LostNode returns a job with two allocations. The node of web[0] is down,
// and no evaluation ran since.
func rv2LostNode(t *testing.T) (*Harness, *structs.Job) {
	t.Helper()
	h, nodes, job := rvHarness(t, 3, rvJob(2, rvUpdate(1, 0)))
	allocs := rvAllocs(job, 2)
	allocs[0].NodeID, allocs[1].NodeID = nodes[0].ID, nodes[1].ID
	rvUpsert(t, h, allocs...)
	rv2Node(t, h, nodes[0].ID, structs.NodeStatusDown)
	return h, job
}

// The job is stopped while web[0] is lost. A gated version is registered later.
// Nothing runs until it is approved, also not web[0] of the version before.
func TestServiceSched_Review_GateAfterStop(t *testing.T) {
	ci.Parallel(t)
	h, job := rv2LostNode(t)
	stopped := rv2Register(t, h, job, false, func(j *structs.Job) { j.Stop = true })
	must.MapLen(t, 1, rvLive(t, h, job))
	must.Eq(t, []int{}, rvLive(t, h, job)[job.Version])
	gated := rv2Register(t, h, stopped, true, func(j *structs.Job) { j.Stop = false })
	d, err := h.State.LatestDeploymentByJobID(nil, gated.Namespace, gated.ID)
	must.NoError(t, err)
	must.True(t, d.WaitsForApproval())
	must.Eq(t, map[uint64][]int{job.Version: {}}, rvLive(t, h, job))
}

// A version removes the group while web[0] is lost. A gated version comes after
// it. The group is gone and does not come back.
func TestServiceSched_Review_GateAfterRemovedGroup(t *testing.T) {
	ci.Parallel(t)
	h, job := rv2LostNode(t)
	without := rv2Register(t, h, job, false, func(j *structs.Job) { j.TaskGroups[0].Name = "other" })
	rv2Register(t, h, without, true, nil)
	allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	for _, a := range allocs {
		if a.TaskGroup == "web" {
			must.True(t, a.TerminalStatus(), must.Sprintf("%s runs with version %d", a.Name, a.Job.Version))
		}
	}
}

// The version that runs was scaled from 2 to 5, and a gated version has count 2.
// One allocation is lost: it is replaced, since 5 is the count until the
// approval. The control was registered with 5.
func TestServiceSched_Review_GateAfterScaleUp(t *testing.T) {
	ci.Parallel(t)
	for name, first := range map[string]int{"registered with 5": 5, "scaled to 5": 2} {
		t.Run(name, func(t *testing.T) {
			h, _, job := rvHarness(t, 8, rvJob(first, rvUpdate(1, 0)))
			replProcess(t, h, job, structs.EvalTriggerJobRegister)
			if first != 5 {
				job = rv2Scale(t, h, job, 5)
			}
			gated := rv2Register(t, h, job, true, func(j *structs.Job) { j.TaskGroups[0].Count = 2 })
			must.Len(t, 5, rvLive(t, h, job)[job.Version])
			allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
			must.NoError(t, err)
			rv2Node(t, h, allocs[0].NodeID, structs.NodeStatusDown)
			replProcess(t, h, gated, structs.EvalTriggerNodeUpdate)
			must.Len(t, 5, rvLive(t, h, job)[job.Version])
		})
	}
}

// web[2] was lost while no node had room, and then the job was scaled from 3 to
// 2. A gated version with count 2 does not start web[2].
func TestServiceSched_Review_GateAfterScaleDown(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job := rvHarness(t, 5, rvJob(3, rvUpdate(1, 0)))
	replProcess(t, h, job, structs.EvalTriggerJobRegister)
	eligibility := func(value string) {
		for _, n := range nodes {
			must.NoError(t, h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, h.NextIndex(), n.ID, value, time.Now().UnixNano(), nil, false))
		}
	}
	eligibility(structs.NodeSchedulingIneligible)
	allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	for _, a := range allocs {
		if a.Index() == 2 {
			rv2Node(t, h, a.NodeID, structs.NodeStatusDown)
		}
	}
	replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
	eligibility(structs.NodeSchedulingEligible)
	job = rv2Scale(t, h, job, 2)
	must.Eq(t, []int{0, 1}, rvLive(t, h, job)[job.Version])
	rv2Register(t, h, job, true, nil)
	must.Eq(t, []int{0, 1}, rvLive(t, h, job)[job.Version])
}

// web[0] is a promoted canary. It is lost or migrates while the deployment is
// paused or has failed. It is replaced in the same evaluation, like an
// allocation of the version before: nothing starts another evaluation.
func TestReconciler_Review_PromotedCanaryIsReplaced(t *testing.T) {
	ci.Parallel(t)
	for _, status := range []string{structs.DeploymentStatusPaused, structs.DeploymentStatusFailed} {
		for _, migrates := range []bool{false, true} {
			t.Run(map[bool]string{false: "lost ", true: "migrates "}[migrates]+status, func(t *testing.T) {
				v1 := rvJob(3, rvUpdate(1, 1))
				v2 := rvNext(v1)
				d := rvDeployment(v2, structs.DeploymentState{
					DesiredTotal: 3, DesiredCanaries: 1, Promoted: true, PlacedAllocs: 1, HealthyAllocs: 1,
				})
				d.Status = status
				promoted := rvAlloc(v2, 0, rvInDeployment(d, pointer.Of(true), true))
				promoted.DeploymentStatus.Canary = false // the promotion takes the mark away
				allocs := []*structs.Allocation{promoted, rvAlloc(v1, 1), rvAlloc(v1, 2)}
				for _, gone := range allocs[:2] { // the second one is the control
					state := make([]*structs.Allocation, len(allocs))
					for i, a := range allocs {
						state[i] = a.Copy()
						if migrates && a == gone {
							rvMigrating(state[i])
						}
					}
					c := rvCase{job: v2, deployment: d, allocs: state}
					if !migrates {
						c.nodes = rvNodes(structs.NodeStatusDown, gone)
					}
					must.Eq(t, []int{int(gone.Index())}, rvPlaced(c.run(t)))
				}
			})
		}
	}
}

// The same, one evaluation later: the canary is stopped as lost. An allocation of
// the version before with the same name is newer than the canary, since it was
// replaced during the canary phase; it was stopped by the update. The place is
// filled all the same.
func TestReconciler_Review_PromotedCanaryBesideNewerName(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 1))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{
		DesiredTotal: 3, DesiredCanaries: 1, Promoted: true, PlacedAllocs: 1, HealthyAllocs: 1,
	})
	d.Status = structs.DeploymentStatusFailed
	promoted := rvAlloc(v2, 0, rvInDeployment(d, pointer.Of(true), true), rvStoppedLost(time.Now()))
	promoted.DeploymentStatus.Canary = false
	promoted.CreateIndex = 10
	updated := rvAlloc(v1, 0)
	updated.DesiredStatus, updated.DesiredDescription = structs.AllocDesiredStatusStop, allocNotNeeded
	updated.ClientStatus, updated.CreateIndex = structs.AllocClientStatusComplete, 20
	r := rvCase{job: v2, deployment: d, allocs: []*structs.Allocation{promoted, updated, rvAlloc(v1, 1), rvAlloc(v1, 2)}}.run(t)
	must.Eq(t, []int{0}, rvPlaced(r))
}

// The client of web[0] went away a second time. One plan marks web[0] as unknown
// and places its replacement, and the servers write the two in any order. web[0]
// names the new replacement in both, not the one from the first time.
func TestServiceSched_Review_SecondDisconnectKeepsLink(t *testing.T) {
	ci.Parallel(t)
	for name, unknownFirst := range map[string]bool{"unknown first": true, "replacement first": false} {
		t.Run(name, func(t *testing.T) {
			h, nodes, job := rvHarness(t, 2, rvJob(1, rvMaxDisconnect(time.Hour)))
			before, original := rvAlloc(job, 0), rvAlloc(job, 0)
			before.DesiredStatus, before.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete
			before.NodeID, original.NodeID = nodes[1].ID, nodes[0].ID
			original.NextAllocation = before.ID
			rvUpsert(t, h, before, original)

			unknown := original.Copy()
			unknown.ClientStatus = structs.AllocClientStatusUnknown
			replacement := rvAlloc(job, 0)
			replacement.NodeID, replacement.PreviousAllocation = nodes[1].ID, original.ID
			updated := []*structs.Allocation{replacement, unknown}
			if unknownFirst {
				updated = []*structs.Allocation{unknown, replacement}
			}
			must.NoError(t, h.State.UpsertPlanResults(structs.MsgTypeTestSetup, h.NextIndex(), &structs.ApplyPlanResultsRequest{
				AllocUpdateRequest: structs.AllocUpdateRequest{Job: job, AllocsUpdated: updated},
			}))
			stored, err := h.State.AllocByID(nil, original.ID)
			must.NoError(t, err)
			must.Eq(t, replacement.ID, stored.NextAllocation)
		})
	}
}

// Of three allocations one was healthy and then lost, so the deployment counts 3
// healthy ones with its replacement. The last one never becomes healthy. The
// deployment is not successful; that it fails at its progress deadline is the
// work of the deployment watcher (deployment_deadline_test.go).
func TestReconciler_Review_NotSuccessfulWhileOneIsUnhealthy(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3, rvUpdate(1, 0))
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 3, PlacedAllocs: 4, HealthyAllocs: 3})
	healthy := rvInDeployment(d, pointer.Of(true), false)
	lost, replacement := rvAlloc(job, 0, rvStoppedLost(time.Now()), healthy), rvAlloc(job, 0, healthy)
	rvReplacedBy(lost, replacement)
	r := rvCase{job: job, deployment: d, allocs: []*structs.Allocation{
		lost, replacement, rvAlloc(job, 1, healthy), rvAlloc(job, 2, rvInDeployment(d, pointer.Of(false), false)),
	}}.run(t)
	must.Len(t, 0, r.deploymentUpdates)
}

// The client of web[2] was away and comes back while a canary of the next version
// waits for its promotion. web[2] is of the version before, like web[0] and web[1]:
// it goes on, or another one takes its place before the promotion.
func TestReconciler_Review_ReturnDuringCanaries(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 1), rvMaxDisconnect(time.Hour))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1, PlacedAllocs: 1})
	back := rvAlloc(v1, 2, rvUnknownSince(time.Now().Add(-time.Minute)))
	back.ClientStatus = structs.AllocClientStatusRunning // the client reported
	r := rvCase{job: v2, deployment: d, allocs: []*structs.Allocation{
		rvAlloc(v1, 0), rvAlloc(v1, 1), back, rvAlloc(v2, 0, rvInDeployment(d, nil, true)),
	}}.run(t)
	if len(rvStopped(r)) > 0 {
		must.Eq(t, []int{2}, rvStopped(r))
		must.Eq(t, []int{2}, rvPlaced(r))
	}

	// It comes back in the evaluation that starts the canary
	r = rvCase{job: v2, allocs: []*structs.Allocation{rvAlloc(v1, 0), rvAlloc(v1, 1), back}}.run(t)
	must.Eq(t, []int{}, rvStopped(r))
	must.Eq(t, []int{0}, rvPlaced(r))
}

// The same with a rolling update that is paused or has failed.
func TestReconciler_Review_ReturnWhileDeploymentWaits(t *testing.T) {
	ci.Parallel(t)
	for _, status := range []string{structs.DeploymentStatusPaused, structs.DeploymentStatusFailed} {
		v1 := rvJob(3, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
		v2 := rvNext(v1)
		d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, PlacedAllocs: 1})
		d.Status = status
		back := rvAlloc(v1, 2, rvUnknownSince(time.Now().Add(-time.Minute)))
		back.ClientStatus = structs.AllocClientStatusRunning
		r := rvCase{job: v2, deployment: d, allocs: []*structs.Allocation{
			rvAlloc(v2, 0, rvInDeployment(d, nil, false)), rvAlloc(v1, 1), back,
		}}.run(t)
		must.Eq(t, []int{}, rvStopped(r))
		must.MapContainsKey(t, r.reconnectUpdates, back.ID)
	}
}

// The group was scaled from 2 to 1 while the client of web[1] was away. It comes back
// while a version waits for its approval: web[0] is the one that runs.
func TestReconciler_Review_GateReturnAboveCount(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(1, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
	v2 := rvNext(v1)
	back := rvAlloc(v1, 1, rvUnknownSince(time.Now().Add(-time.Minute)))
	back.ClientStatus = structs.AllocClientStatusRunning
	r := rvCase{job: v2, deployment: rvWaiting(v2), allocs: []*structs.Allocation{rvAlloc(v1, 0), back}}.run(t)
	must.Eq(t, []int{1}, rvStopped(r))

	// Without web[0] it is the only one
	r = rvCase{job: v2, deployment: rvWaiting(v2), allocs: []*structs.Allocation{back}}.run(t)
	must.Eq(t, []int{}, rvStopped(r))
}

// web[0] of version 1 comes back when version 2 has replaced it and version 3
// waits for its approval. Version 2 is the one that runs, so it is stopped.
func TestReconciler_Review_GateReturnOfOlderVersion(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(1, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
	v2 := rvNext(v1)
	v3 := rvNext(v2)
	v3.Gated = true
	d := rvDeployment(v3, structs.DeploymentState{DesiredTotal: 1})
	d.Status, d.Gate = structs.DeploymentStatusPending, &structs.DeploymentGate{WaitingSince: time.Now().UnixNano()}
	back := rvAlloc(v1, 0, rvUnknownSince(time.Now().Add(-time.Minute)))
	back.ClientStatus = structs.AllocClientStatusRunning
	r := rvCase{job: v3, deployment: d, allocs: []*structs.Allocation{back, rvAlloc(v2, 0)}}.run(t)
	must.Len(t, 1, r.stop)
	must.Eq(t, back.ID, r.stop[0].alloc.ID)
}

// web[2] of the version before was lost and had no room, and one of four canaries is
// missing. One evaluation places both: the canary does not take the name.
func TestReconciler_Review_LostBesideNewCanary(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 4))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 4, PlacedAllocs: 3})
	lost := rvAlloc(v1, 2, rvStoppedLost(time.Now()))
	allocs := []*structs.Allocation{rvAlloc(v1, 0), rvAlloc(v1, 1), lost}
	for _, index := range []int{0, 1, 3} {
		allocs = append(allocs, rvAlloc(v2, index, rvInDeployment(d, nil, true)))
	}
	r := rvCase{job: v2, deployment: d, allocs: allocs}.run(t)
	must.Eq(t, []int{2, 2}, rvPlaced(r))
	must.True(t, r.place[0].canary != r.place[1].canary)
	for _, p := range r.place {
		if !p.canary {
			must.Eq(t, lost, p.previousAlloc)
		}
	}
}

// web[1] and web[2] run beside canaries with the same names, and web[1] is on a
// draining node, or failed. Its replacement is web[1] again, and the names stay
// different after the promotion.
func TestServiceSched_Review_NameBesideCanary(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(*structs.Allocation){
		"migrates": rvMigrating, "failed": rvFailedAt(time.Now().Add(-time.Hour)),
	} {
		t.Run(name, func(t *testing.T) {
			h, nodes, v1 := rvHarness(t, 6, rvJob(3, rvUpdate(1, 3)))
			allocs := rvAllocs(v1, 3)
			for i, a := range allocs {
				a.NodeID = nodes[i].ID
			}
			rvUpsert(t, h, allocs...)
			rv2Register(t, h, v1, false, nil)
			must.Eq(t, map[uint64][]int{v1.Version: {0, 1, 2}, v1.Version + 1: {0, 1, 2}}, rvLive(t, h, v1))

			gone := allocs[1].Copy()
			change(gone)
			must.NoError(t, h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{gone}))
			must.NoError(t, h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, h.NextIndex(),
				map[string]*structs.DesiredTransition{gone.ID: &gone.DesiredTransition}, nil))
			job, err := h.State.JobByID(nil, v1.Namespace, v1.ID)
			must.NoError(t, err)
			replProcess(t, h, job, structs.EvalTriggerNodeDrain)
			must.Eq(t, map[uint64][]int{v1.Version: {0, 1, 2}, v1.Version + 1: {0, 1, 2}}, rvLive(t, h, v1))
		})
	}
}

// All allocations of a failed deployment are healthy. It stays failed: the plan has
// no update for it.
func TestReconciler_Review_FailedDeploymentStaysFailed(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(2, rvUpdate(1, 0))
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 2, PlacedAllocs: 2, HealthyAllocs: 2})
	d.Status = structs.DeploymentStatusFailed
	r := rvCase{job: job, deployment: d, allocs: rvAllocs(job, 2, rvInDeployment(d, pointer.Of(true), false))}.run(t)
	must.Len(t, 0, r.deploymentUpdates)
}

// The group was scaled from 2 to 3 while its deployment is paused, and the 2 are
// healthy. The third one waits for the deployment, so the deployment is not over: when
// it goes on, the evaluation places the third one and ends the deployment.
func TestReconciler_Review_PausedWithScaleUp(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3, rvUpdate(1, 0))
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 2, PlacedAllocs: 2, HealthyAllocs: 2, ScaleAdded: 1})
	allocs := rvAllocs(job, 2, rvInDeployment(d, pointer.Of(true), false))
	d.Status = structs.DeploymentStatusPaused
	r := rvCase{job: job, deployment: d, allocs: allocs}.run(t)
	must.Len(t, 0, r.place)
	must.Len(t, 0, r.deploymentUpdates)

	d.Status = structs.DeploymentStatusRunning
	r = rvCase{job: job, deployment: d, allocs: allocs}.run(t)
	must.Eq(t, []int{2}, rvPlaced(r))
	must.Len(t, 1, r.deploymentUpdates)
	must.Eq(t, structs.DeploymentStatusSuccessful, r.deploymentUpdates[0].Status)
}

// The client of web[2] was away, and web[2] has failed when it is back. It is replaced
// while a version waits for its approval, while a canary waits for its promotion, and
// with a paused deployment.
func TestReconciler_Review_FailedOnReturn(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 1), rvMaxDisconnect(time.Hour))
	v2 := rvNext(v1)
	canary := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1, PlacedAllocs: 1})
	paused := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1, Promoted: true})
	paused.Status = structs.DeploymentStatusPaused

	for name, tc := range map[string]struct {
		deployment *structs.Deployment
		more       []*structs.Allocation
	}{
		"gate":   {deployment: rvWaiting(v2)},
		"canary": {deployment: canary, more: rvAllocs(v2, 1, rvInDeployment(canary, nil, true))},
		"paused": {deployment: paused},
	} {
		t.Run(name, func(t *testing.T) {
			failed := rvAlloc(v1, 2, rvUnknownSince(time.Now().Add(-time.Minute)), rvFailedAt(time.Now()))
			allocs := append(rvAllocs(v1, 2), failed)
			r := rvCase{job: v2, deployment: tc.deployment, allocs: append(allocs, tc.more...)}.run(t)
			must.Eq(t, []int{2}, rvStopped(r))
			must.Eq(t, []int{2}, rvPlaced(r))
			must.Eq(t, failed, r.place[0].previousAlloc)

			// No node had room for it
			failed.DesiredStatus = structs.AllocDesiredStatusStop
			failed.DesiredDescription = allocRescheduled
			r = rvCase{job: v2, deployment: tc.deployment, allocs: append(allocs, tc.more...)}.run(t)
			must.Eq(t, []int{2}, rvPlaced(r))

			// It was away once before: its replacement was stopped then
			replacement := rvAlloc(v1, 2, func(a *structs.Allocation) {
				a.CreateIndex = failed.CreateIndex + 10
				a.CreateTime = time.Now().Add(-29 * time.Minute).UnixNano()
				a.PreviousAllocation = failed.ID
				a.DesiredStatus = structs.AllocDesiredStatusStop
				a.DesiredDescription = allocReconnected
				a.ClientStatus = structs.AllocClientStatusComplete
			})
			failed.NextAllocation = replacement.ID
			state := func(status string, ago time.Duration) *structs.AllocState {
				return &structs.AllocState{Field: structs.AllocStateFieldClientStatus, Value: status, Time: time.Now().Add(-ago)}
			}
			failed.AllocStates = []*structs.AllocState{
				state(structs.AllocClientStatusUnknown, 30*time.Minute),
				state(structs.AllocClientStatusRunning, 20*time.Minute),
				state(structs.AllocClientStatusUnknown, time.Minute),
			}
			allocs = append(allocs, replacement)
			r = rvCase{job: v2, deployment: tc.deployment, allocs: append(allocs, tc.more...)}.run(t)
			must.Eq(t, []int{2}, rvPlaced(r))
			failed.DesiredStatus = structs.AllocDesiredStatusRun
			r = rvCase{job: v2, deployment: tc.deployment, allocs: append(allocs, tc.more...)}.run(t)
			must.Eq(t, []int{2}, rvStopped(r))
			must.Eq(t, []int{2}, rvPlaced(r))
			must.Eq(t, failed, r.place[0].previousAlloc)
		})
	}
}

// The client of web[2] is back while a version with a lower count waits for its
// approval. The stop of web[2] is held, so its return is recorded as always.
func TestReconciler_Review_GateReturnIsRecorded(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
	v2 := rvNext(v1)
	v2.TaskGroups[0].Count = 1
	back := rvAlloc(v1, 2, rvUnknownSince(time.Now().Add(-time.Minute)))
	back.ClientStatus = structs.AllocClientStatusRunning
	r := rvCase{job: v2, deployment: rvWaiting(v2), allocs: append(rvAllocs(v1, 2), back)}.run(t)
	must.Eq(t, []int{}, rvStopped(r))
	must.MapContainsKey(t, r.reconnectUpdates, back.ID)
}

// The client of web[2] is away, and the delay of its rescheduling is over while places
// wait. It gets a replacement and is not stopped, so that it can go on when its client
// is back.
func TestReconciler_Review_UnknownRescheduledWhileDeploymentWaits(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 1), rvMaxDisconnect(time.Hour))
	v2 := rvNext(v1)
	canary := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1, PlacedAllocs: 1})
	paused := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1, Promoted: true})
	paused.Status = structs.DeploymentStatusPaused

	for name, tc := range map[string]struct {
		job        *structs.Job
		deployment *structs.Deployment
		more       []*structs.Allocation
	}{
		"none":   {job: v1},
		"gate":   {job: v2, deployment: rvWaiting(v2)},
		"canary": {job: v2, deployment: canary, more: rvAllocs(v2, 1, rvInDeployment(canary, nil, true))},
		"paused": {job: v2, deployment: paused},
	} {
		t.Run(name, func(t *testing.T) {
			unknown := rvAlloc(v1, 2, rvUnknownSince(time.Now().Add(-10*time.Minute)))
			unknown.FollowupEvalID = "followup"
			allocs := append(rvAllocs(v1, 2), unknown)
			r := rvCase{job: tc.job, deployment: tc.deployment, evalID: "followup", allocs: append(allocs, tc.more...)}.run(t)
			must.Eq(t, []int{}, rvStopped(r))
			must.Eq(t, []int{2}, rvPlaced(r))
			must.Eq(t, unknown, r.place[0].previousAlloc)
		})
	}
}

// The job was purged and registered again. An allocation of the job before that gave up
// has no place in the new one, whether it has attempts left or not. One of an earlier
// version of the same registration keeps its place.
func TestReconciler_Review_GaveUpBeforePurge(t *testing.T) {
	ci.Parallel(t)
	old := rvJob(3)
	old.CreateIndex = 10
	again := rvNext(old)
	again.Version = 0
	again.CreateIndex = 50
	noAttempts := func(a *structs.Allocation) {
		rvFailedAt(time.Now())(a)
		a.Job = a.Job.Copy()
		a.Job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
	}
	for name, failed := range map[string]*structs.Allocation{
		"gave up": rvAlloc(old, 1, noAttempts),
		"waits":   rvAlloc(old, 1, rvFailedAt(time.Now())),
	} {
		t.Run(name, func(t *testing.T) {
			r := rvCase{job: again, allocs: []*structs.Allocation{failed}}.run(t)
			must.Eq(t, []int{1}, rvStopped(r)) // or the garbage collection keeps it
			must.Eq(t, []int{0, 1, 2}, rvPlaced(r))
			for _, p := range r.place {
				must.Nil(t, p.previousAlloc)
			}
			must.MapEmpty(t, r.desiredFollowupEvals)
		})
	}

	// While the new job waits for its approval the one before goes on
	r := rvCase{job: again, deployment: rvWaiting(again), allocs: append(rvAllocs(old, 1), rvAlloc(old, 1, rvFailedAt(time.Now().Add(-time.Hour))))}.run(t)
	must.Eq(t, []int{1}, rvStopped(r))
	must.Eq(t, []int{1}, rvPlaced(r))

	next := rvNext(old)
	r = rvCase{job: next, allocs: append(rvAllocs(old, 1), rvAlloc(old, 1, noAttempts))}.run(t)
	must.Eq(t, []int{}, rvStopped(r))
	must.Eq(t, []int{2}, rvPlaced(r))

	// The client of a lost one may still run it, also after a purge
	policy := rvStopAfter(time.Hour)
	old, again = rvJob(1, policy), rvNext(rvJob(1, policy))
	old.CreateIndex, again.CreateIndex, again.Version = 10, 50, 0
	r = rvCase{job: again, allocs: []*structs.Allocation{rvAlloc(old, 0, rvStoppedLost(time.Now()))}}.run(t)
	must.Eq(t, []int{}, rvPlaced(r))
}

// The group was scaled from 3 to 1. web[0] had to migrate and had no room, and the client
// of web[2] is away: web[0] is placed, and web[2] waits for its client without a place.
func TestReconciler_Review_UnknownAboveCount(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(1, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
	unknown := rvAlloc(job, 2, rvUnknownSince(time.Now().Add(-time.Minute)))
	unknown.FollowupEvalID = "timeout"
	r := rvCase{job: job, allocs: []*structs.Allocation{unknown}}.run(t)
	must.Eq(t, []int{}, rvStopped(r))
	must.Eq(t, []int{0}, rvPlaced(r))

	// The same when a new version is registered
	r = rvCase{job: rvNext(job), allocs: []*structs.Allocation{unknown}}.run(t)
	must.Eq(t, []int{}, rvStopped(r))
	must.Eq(t, []int{0}, rvPlaced(r))
	must.Len(t, 0, r.destructiveUpdate)

	// One below the count keeps its place until the delay of its reschedule block is over
	unknown = rvAlloc(job, 0, rvUnknownSince(time.Now().Add(-10*time.Second)))
	unknown.FollowupEvalID = "timeout"
	r = rvCase{job: job, allocs: []*structs.Allocation{unknown}}.run(t)
	must.Eq(t, []int{}, rvPlaced(r))
}

// One of two canaries was lost and had no room, and all of the version before are lost
// too. When there is room one evaluation places the canary as well.
func TestReconciler_Review_LostCanaryWithoutOldOnes(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(2, rvUpdate(1, 2))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 2, DesiredCanaries: 2, PlacedAllocs: 2})
	r := rvCase{job: v2, deployment: d, allocs: []*structs.Allocation{
		rvAlloc(v1, 0, rvStoppedLost(time.Now())), rvAlloc(v1, 1, rvStoppedLost(time.Now())),
		rvAlloc(v2, 0, rvInDeployment(d, nil, true)),
		rvAlloc(v2, 1, rvInDeployment(d, nil, true), rvStoppedLost(time.Now())),
	}}.run(t)
	canaries := []int{}
	for _, p := range r.place {
		if p.canary {
			canaries = append(canaries, int(allocNameToIndex(p.name)))
		}
	}
	must.Eq(t, []int{1}, canaries)
	must.Eq(t, []int{0, 1, 1}, rvPlaced(r))
	must.Len(t, 0, r.deploymentUpdates)
}

// A deployment was made to replace an allocation of an older version, and had no room
// for it. Then the clients of the others came back, and the group is complete without
// it: the deployment is over.
func TestReconciler_Review_DeploymentWithoutWorkEnds(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(2, rvUpdate(1, 0))
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 1})
	r := rvCase{job: job, deployment: d, allocs: rvAllocs(job, 2)}.run(t)
	must.Len(t, 0, r.place)
	must.Len(t, 1, r.deploymentUpdates)
	must.Eq(t, structs.DeploymentStatusSuccessful, r.deploymentUpdates[0].Status)

	// Not while one is missing, or when the deployment has placed one
	r = rvCase{job: job, deployment: d, allocs: rvAllocs(job, 1)}.run(t)
	must.Len(t, 0, r.deploymentUpdates)
	d.TaskGroups["web"].PlacedAllocs = 1
	r = rvCase{job: job, deployment: d, allocs: rvAllocs(job, 2)}.run(t)
	must.Len(t, 0, r.deploymentUpdates)
}

// The client of web[1] is disconnected, and another web[1] runs. The canaries of the next
// version have an index each: web[1] is no duplicate of a canary, which stands beside the
// allocations of its name in any case. It stays so after the promotion.
func TestServiceSched_Review_CanaryBesideTwoOfOneIndex(t *testing.T) {
	ci.Parallel(t)
	const count = 4
	h, nodes, job := rvHarness(t, 10, rvJob(count, rvUpdate(count, count), rvMaxDisconnect(time.Hour)))
	for i, index := range []int{0, 1, 2, 1} {
		rvUpsert(t, h, rvAlloc(job, index, func(a *structs.Allocation) {
			a.NodeID = nodes[i].ID
			if i == 3 {
				rvUnknownSince(time.Now())(a)
			}
		}))
	}
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[3].ID,
		structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))

	next := job.Copy()
	destructiveChange(next)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	next, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	replProcess(t, h, next, structs.EvalTriggerJobRegister)
	must.Eq(t, []int{0, 1, 2, 3}, rvLive(t, h, job)[next.Version])

	var canaries []*structs.Allocation
	allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	for _, a := range allocs {
		if a.Job.Version == next.Version {
			a = a.Copy()
			a.ClientStatus = structs.AllocClientStatusRunning
			a.DeploymentStatus.Healthy = pointer.Of(true)
			canaries = append(canaries, a)
		}
	}
	rvUpsert(t, h, canaries...)
	d, err := h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.NoError(t, h.State.UpdateDeploymentPromotion(structs.MsgTypeTestSetup, h.NextIndex(), &structs.ApplyDeploymentPromoteRequest{
		DeploymentPromoteRequest: structs.DeploymentPromoteRequest{DeploymentID: d.ID, All: true},
	}))
	replProcess(t, h, next, structs.EvalTriggerDeploymentWatcher)
	live := rvLive(t, h, job)
	must.Eq(t, []int{0, 1, 2, 3}, live[next.Version])
	must.Len(t, 0, live[job.Version])
}

// An allocation of a batch job did its work while its client was disconnected, and it was
// replaced before the client came back. Its replacement does the work once more, so it is
// stopped, also one that waits to be rescheduled. When the replacement did the work too,
// nothing is stopped. Nothing is placed in any case.
func TestReconciler_Review_BatchFinishedWhileAway(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	finished := func(a *structs.Allocation) {
		a.ClientStatus = structs.AllocClientStatusComplete
		a.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, StartedAt: now.Add(-time.Hour), FinishedAt: now}}
	}
	for _, c := range []struct {
		name         string
		original     func(*structs.Allocation)
		replacements []func(*structs.Allocation)
		stopped      int
	}{
		{name: "one runs", original: finished, replacements: []func(*structs.Allocation){func(*structs.Allocation) {}}, stopped: 1},
		{name: "one waits for its reschedule", original: finished, replacements: []func(*structs.Allocation){rvFailedAt(now)}, stopped: 1},
		{name: "the second one runs", original: finished, replacements: []func(*structs.Allocation){
			func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop; rvFailedAt(now)(a) }, func(*structs.Allocation) {},
		}, stopped: 1},
		{name: "both finished", original: finished, replacements: []func(*structs.Allocation){finished}},
	} {
		t.Run(c.name, func(t *testing.T) {
			job := rvJob(2, rvMaxDisconnect(time.Hour))
			job.Type = structs.JobTypeBatch
			original := rvAlloc(job, 0, rvUnknownSince(now.Add(-time.Minute)), c.original)
			allocs := []*structs.Allocation{original, rvAlloc(job, 1)}
			last := original
			for _, change := range c.replacements {
				next := rvAlloc(job, 0, change)
				last.NextAllocation, next.PreviousAllocation = next.ID, last.ID
				allocs = append(allocs, next)
				last = next
			}
			reconcile := func() *reconcileResults {
				return NewAllocReconciler(testlog.HCLogger(t), allocUpdateFnIgnore, true, job.ID, job,
					nil, allocs, nil, "", 50, true).Compute()
			}
			r := reconcile()
			must.Len(t, c.stopped, r.stop)
			must.Len(t, 0, r.place)
			must.MapEmpty(t, r.desiredFollowupEvals)
			for _, s := range r.stop {
				must.Eq(t, last.ID, s.alloc.ID)
				s.alloc.DesiredStatus, s.alloc.DesiredDescription = structs.AllocDesiredStatusStop, s.statusDescription
			}
			r = reconcile()
			must.Len(t, 0, r.stop)
			must.Len(t, 0, r.place)
		})
	}
}
