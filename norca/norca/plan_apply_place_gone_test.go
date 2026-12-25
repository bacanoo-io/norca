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
