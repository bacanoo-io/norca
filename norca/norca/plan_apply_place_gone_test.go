// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"testing"

	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// A plan that only notes that the places of two allocations are gone goes through the applier
// and Raft. The state has the note, and nothing else of the allocations changed. One that was
// collected since is left out. The API does not show the note.
func TestPlanApply_PlacesGone(t *testing.T) {
	ci.Parallel(t)
	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	lost, preempted := mock.Alloc(), mock.Alloc()
	lost.DesiredStatus, lost.DesiredDescription, lost.ClientStatus = structs.AllocDesiredStatusStop, "alloc is lost since its node is down", structs.AllocClientStatusLost
	preempted.Job, preempted.JobID = lost.Job, lost.JobID
	preempted.DesiredStatus, preempted.DesiredDescription, preempted.ClientStatus = structs.AllocDesiredStatusEvict, "Preempted by alloc ID other", structs.AllocClientStatusComplete
	must.NoError(t, s1.State().UpsertAllocs(structs.MsgTypeTestSetup, 1000, []*structs.Allocation{lost, preempted}))

	snap, err := s1.State().Snapshot()
	must.NoError(t, err)
	plan := &structs.Plan{Job: lost.Job, PlacesGone: []string{lost.ID, preempted.ID, uuid.Generate()}}
	must.False(t, plan.IsNoOp())
	pool := NewEvaluatePool(1, 1)
	defer pool.Shutdown()
	result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
	must.NoError(t, err)
	must.False(t, result.IsNoOp())
	future, err := s1.applyPlan(plan, result, snap)
	must.NoError(t, err)
	index, err := planWaitFuture(future)
	must.NoError(t, err)

	for _, was := range []*structs.Allocation{lost, preempted} {
		got, err := s1.State().AllocByID(nil, was.ID)
		must.NoError(t, err)
		must.True(t, got.PlaceGone)
		must.Eq(t, index, got.ModifyIndex)
		must.Eq(t, was.DesiredStatus, got.DesiredStatus)
		must.Eq(t, was.DesiredDescription, got.DesiredDescription)
		must.Eq(t, was.ClientStatus, got.ClientStatus)

		var buf bytes.Buffer
		must.NoError(t, codec.NewEncoder(&buf, structs.JsonHandleWithExtensions).Encode(got))
		must.StrContains(t, buf.String(), `"DesiredDescription"`)
		must.StrNotContains(t, buf.String(), "PlaceGone")
	}
}

// The note that a place is gone is in a snapshot of the state, and in a plan on its way to the
// leader and in Raft.
func TestPlanApply_PlacesGone_Stored(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)
	a := mock.Alloc()
	a.PlaceGone = true
	must.NoError(t, fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, 1000, []*structs.Allocation{a}))
	got, err := testSnapshotRestore(t, fsm).State().AllocByID(nil, a.ID)
	must.NoError(t, err)
	must.True(t, got.PlaceGone)

	buf, err := structs.Encode(structs.ApplyPlanResultsRequestType, &structs.PlanRequest{Plan: &structs.Plan{PlacesGone: []string{a.ID}}})
	must.NoError(t, err)
	var req structs.PlanRequest
	must.NoError(t, structs.Decode(buf[1:], &req))
	must.Eq(t, []string{a.ID}, req.Plan.PlacesGone)
}

// A node refuses its part of the plan. The note of a place is applied with the rest, but not
// when the plan is for all or nothing.
func TestPlanApply_PlacesGone_PartialPlan(t *testing.T) {
	ci.Parallel(t)
	for _, allAtOnce := range []bool{false, true} {
		store := testStateStore(t)
		node := mock.Node()
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
		gone, placed := mock.Alloc(), mock.Alloc()
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{gone}))
		snap, err := store.Snapshot()
		must.NoError(t, err)
		placed.NodeID = node.ID
		placed.AllocatedResources.Tasks["web"].Cpu.CpuShares = 1 << 30
		plan := &structs.Plan{Job: gone.Job, AllAtOnce: allAtOnce, PlacesGone: []string{gone.ID},
			NodeAllocation: map[string][]*structs.Allocation{node.ID: {placed}}}
		pool := NewEvaluatePool(1, 1)
		result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
		pool.Shutdown()
		must.NoError(t, err)
		must.MapEmpty(t, result.NodeAllocation)
		must.Positive(t, result.RefreshIndex)
		must.Eq(t, allAtOnce, len(result.PlacesGone) == 0)
	}
}
