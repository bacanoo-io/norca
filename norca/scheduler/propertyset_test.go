// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestPropertySet_Plan: the use of a value is what runs there, without what the plan
// stops of it, and with what the plan places. An allocation that did not count
// takes nothing off when it is stopped, and one that is updated in place counts
// once.
func TestPropertySet_Plan(t *testing.T) {
	ci.Parallel(t)

	// The allocations of the state are running, but for "failed" and "lost"
	for _, tc := range []struct {
		name    string
		running []string
		stop    []string
		place   int
		inPlace []string
		used    uint64
	}{
		{name: "nothing planned", running: []string{"a", "b"}, used: 2},
		{name: "one replaced", running: []string{"a", "b"}, stop: []string{"a"}, place: 1, used: 2},
		{name: "two replaced", running: []string{"a", "b"}, stop: []string{"a", "b"}, place: 2, used: 2},
		{name: "two stopped, one placed", running: []string{"a", "b"}, stop: []string{"a", "b"}, place: 1, used: 1},
		{name: "a failed one replaced", running: []string{"a", "failed"}, stop: []string{"failed"}, place: 1, used: 2},
		{name: "a failed one to replace", running: []string{"a", "failed"}, stop: []string{"failed"}, used: 1},
		{name: "a lost one replaced", running: []string{"a", "lost"}, stop: []string{"lost"}, place: 1, used: 2},
		{name: "updated in place", running: []string{"a", "b"}, inPlace: []string{"a"}, used: 2},
		{name: "updated in place beside a stop", running: []string{"a", "b"}, inPlace: []string{"a"}, stop: []string{"b"}, used: 1},
		{name: "placed only", place: 2, used: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, ctx := testContext(t)
			node := mock.Node()
			must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 100, node))
			job := mock.Job()
			must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 101, nil, job))

			stored := map[string]*structs.Allocation{}
			for i, name := range tc.running {
				alloc := runningAlloc(node, job, 50, 100)
				switch name {
				case "failed":
					alloc.ClientStatus = structs.AllocClientStatusFailed
				case "lost":
					alloc.ClientStatus = structs.AllocClientStatusLost
				}
				must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, uint64(102+i), []*structs.Allocation{alloc}))
				stored[name] = alloc
			}
			plan := ctx.Plan()
			plan.Job = job
			for _, name := range tc.stop {
				plan.AppendStoppedAlloc(stored[name], "", "", "")
			}
			for _, name := range tc.inPlace {
				plan.AppendAlloc(stored[name].Copy(), nil)
			}
			for range tc.place {
				plan.AppendAlloc(runningAlloc(node, job, 50, 100), nil)
			}

			pset := NewPropertySet(ctx, job)
			pset.SetJobConstraint(&structs.Constraint{LTarget: "${node.datacenter}", Operand: structs.ConstraintDistinctProperty, RTarget: "2"})
			_, problem, used := pset.UsedCount(node, "web")
			must.Eq(t, "", problem)
			must.Eq(t, tc.used, used)
		})
	}
}

// TestPropertySet_RegisteredAgain: the allocations of an earlier registration of the
// job count until they are stopped.
func TestPropertySet_RegisteredAgain(t *testing.T) {
	ci.Parallel(t)

	state, ctx := testContext(t)
	node := mock.Node()
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 100, node))
	job := mock.Job()
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 101, nil, job))
	alloc := runningAlloc(node, job, 50, 100)
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 102, []*structs.Allocation{alloc}))
	must.NoError(t, state.DeleteJob(103, job.Namespace, job.ID))
	again := job.Copy()
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 104, nil, again))
	ctx.Plan().Job = again

	pset := NewPropertySet(ctx, again)
	pset.SetJobConstraint(&structs.Constraint{LTarget: "${node.datacenter}", Operand: structs.ConstraintDistinctProperty})
	ok, _ := pset.SatisfiesDistinctProperties(node, "web")
	must.False(t, ok)

	ctx.Plan().AppendStoppedAlloc(alloc, "", "", "")
	pset.PopulateProposed()
	ok, reason := pset.SatisfiesDistinctProperties(node, "web")
	must.True(t, ok, must.Sprint(reason))
}
