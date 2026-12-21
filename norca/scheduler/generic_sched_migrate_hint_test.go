// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// migrateHintNode registers a ready node in the datacenter dc.
func migrateHintNode(t *testing.T, h *Harness, dc string) *structs.Node {
	t.Helper()
	node := mock.Node()
	node.Datacenter = dc
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	return node
}

// migrateHintDrainNode registers a draining node in the datacenter dc.
func migrateHintDrainNode(t *testing.T, h *Harness, dc string) *structs.Node {
	t.Helper()
	node := mock.DrainNode()
	node.Datacenter = dc
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	return node
}

// migrateHintAlloc returns the allocation web[index] of job on the node,
// marked to migrate with the given transition.
func migrateHintAlloc(job *structs.Job, node *structs.Node, index int, transition structs.DesiredTransition) *structs.Allocation {
	alloc := mock.Alloc()
	alloc.Job = job
	alloc.JobID = job.ID
	alloc.NodeID = node.ID
	alloc.Name = structs.AllocName(job.ID, job.TaskGroups[0].Name, uint(index))
	alloc.DesiredTransition = transition
	return alloc
}

// processMigrateHint stores the job and its allocations, processes the
// evaluation of a node update of nodeID and returns its single plan.
func processMigrateHint(t *testing.T, h *Harness, job *structs.Job, nodeID string, allocs ...*structs.Allocation) *structs.Plan {
	t.Helper()
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))

	eval := &structs.Evaluation{
		Namespace:   structs.DefaultNamespace,
		ID:          uuid.Generate(),
		Priority:    50,
		TriggeredBy: structs.EvalTriggerNodeUpdate,
		JobID:       job.ID,
		NodeID:      nodeID,
		Status:      structs.EvalStatusPending,
	}
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(t, h.Process(NewServiceScheduler, eval))
	must.Len(t, 1, h.Plans)
	return h.Plans[0]
}

// migrateHintPlaced returns the allocations the plan places, by name.
func migrateHintPlaced(plan *structs.Plan) map[string]*structs.Allocation {
	placed := make(map[string]*structs.Allocation)
	for _, allocs := range plan.NodeAllocation {
		for _, alloc := range allocs {
			placed[alloc.Name] = alloc
		}
	}
	return placed
}

// TestServiceSched_MigrateHint_Datacenter asserts that the replacement of an
// allocation with MigrateDatacenter is placed in that datacenter, also when a
// spread of the group prefers the other datacenter of the job.
func TestServiceSched_MigrateHint_Datacenter(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		spread bool
	}{
		{name: "no spread"},
		{name: "spread prefers dc2", spread: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			drain := migrateHintDrainNode(t, h, "dc1")
			dc1 := migrateHintNode(t, h, "dc1")
			for range 4 {
				migrateHintNode(t, h, "dc2")
			}

			job := mock.Job()
			job.Datacenters = []string{"dc1", "dc2"}
			job.TaskGroups[0].Count = 1
			if tc.spread {
				job.TaskGroups[0].Spreads = []*structs.Spread{{
					Attribute:    "${node.datacenter}",
					Weight:       100,
					SpreadTarget: []*structs.SpreadTarget{{Value: "dc2", Percent: 100}},
				}}
			}

			alloc := migrateHintAlloc(job, drain, 0, structs.DesiredTransition{
				Migrate:           pointer.Of(true),
				MigrateDatacenter: pointer.Of("dc1"),
			})
			plan := processMigrateHint(t, h, job, drain.ID, alloc)

			must.Len(t, 1, plan.NodeUpdate[drain.ID])
			placed := migrateHintPlaced(plan)
			must.MapLen(t, 1, placed)
			must.Eq(t, dc1.ID, placed[alloc.Name].NodeID)
			must.Eq(t, alloc.ID, placed[alloc.Name].PreviousAllocation)
			h.AssertEvalStatus(t, structs.EvalStatusComplete)
		})
	}
}

// TestServiceSched_MigrateHint_Node asserts that the replacement of an
// allocation with MigrateNode is placed on that node, also when an affinity
// of the group prefers another node.
func TestServiceSched_MigrateHint_Node(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	drain := migrateHintDrainNode(t, h, "dc1")
	nodes := []*structs.Node{
		migrateHintNode(t, h, "dc1"),
		migrateHintNode(t, h, "dc1"),
		migrateHintNode(t, h, "dc1"),
	}
	target := nodes[2]

	job := mock.Job()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Affinities = []*structs.Affinity{{
		LTarget: "${node.unique.id}", RTarget: nodes[0].ID, Operand: "=", Weight: 100,
	}}

	alloc := migrateHintAlloc(job, drain, 0, structs.DesiredTransition{
		Migrate:     pointer.Of(true),
		MigrateNode: pointer.Of(target.ID),
	})
	plan := processMigrateHint(t, h, job, drain.ID, alloc)

	placed := migrateHintPlaced(plan)
	must.MapLen(t, 1, placed)
	must.Eq(t, target.ID, placed[alloc.Name].NodeID)
	h.AssertEvalStatus(t, structs.EvalStatusComplete)
}

// TestServiceSched_MigrateHint_Infeasible asserts that a replacement whose
// hint no node fits is not placed elsewhere: the placement is blocked like any
// other, and the failed group metric names the hint. The stop of the migrating
// allocation stays in the plan, as for every migration whose replacement finds
// no node (TestServiceSched_NodeDrain_Sticky): only the stop of a destructive
// update and of a reschedule is taken back.
func TestServiceSched_MigrateHint_Infeasible(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	drain := migrateHintDrainNode(t, h, "dc1")
	for range 3 {
		migrateHintNode(t, h, "dc1")
	}
	down := mock.Node()
	down.Datacenter = "dc2"
	down.Status = structs.NodeStatusDown
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), down))

	job := mock.Job()
	job.Datacenters = []string{"dc1", "dc2"}
	job.TaskGroups[0].Count = 1

	alloc := migrateHintAlloc(job, drain, 0, structs.DesiredTransition{
		Migrate:           pointer.Of(true),
		MigrateDatacenter: pointer.Of("dc2"),
	})
	plan := processMigrateHint(t, h, job, drain.ID, alloc)

	// No placement happens.
	must.MapEmpty(t, migrateHintPlaced(plan))

	// The stop of the migration stays, as without a hint.
	must.Len(t, 1, plan.NodeUpdate[drain.ID])
	must.Eq(t, alloc.ID, plan.NodeUpdate[drain.ID][0].ID)

	// A blocked evaluation is created.
	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, structs.EvalStatusBlocked, h.CreateEvals[0].Status)

	// The failed group metric names the hint.
	must.Len(t, 1, h.Evals)
	metrics := h.Evals[0].FailedTGAllocs[job.TaskGroups[0].Name]
	must.NotNil(t, metrics)
	must.Eq(t, 3, metrics.ConstraintFiltered["migrate hint: datacenter dc2"])
}

// TestServiceSched_MigrateHint_NotCarriedOver asserts that the replacement
// does not carry the hint of the allocation it replaces. It is a regression
// guard: it cannot fail on the code as written, because the replacement is
// built fresh in computePlacements and never copies the DesiredTransition
// of the previous allocation.
func TestServiceSched_MigrateHint_NotCarriedOver(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	drain := migrateHintDrainNode(t, h, "dc1")
	migrateHintNode(t, h, "dc1")
	node := migrateHintNode(t, h, "dc1")

	job := mock.Job()
	job.TaskGroups[0].Count = 1

	alloc := migrateHintAlloc(job, drain, 0, structs.DesiredTransition{
		Migrate:           pointer.Of(true),
		MigrateDatacenter: pointer.Of("dc1"),
		MigrateNode:       pointer.Of(node.ID),
	})
	plan := processMigrateHint(t, h, job, drain.ID, alloc)

	placed := migrateHintPlaced(plan)
	must.MapLen(t, 1, placed)
	replacement := placed[alloc.Name]

	dc, nodeID := replacement.DesiredTransition.MigrateHint()
	must.Eq(t, "", dc)
	must.Eq(t, "", nodeID)
	must.Nil(t, replacement.DesiredTransition.Migrate)
}

// TestServiceSched_MigrateHint_PreferredNodeFiltered asserts that the
// previous node, preferred for a migrating ephemeral disk, is not chosen when
// it is outside the hint.
func TestServiceSched_MigrateHint_PreferredNodeFiltered(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	prev := migrateHintNode(t, h, "dc1")
	target := migrateHintNode(t, h, "dc2")

	job := mock.Job()
	job.Datacenters = []string{"dc1", "dc2"}
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].EphemeralDisk.Migrate = true

	alloc := migrateHintAlloc(job, prev, 0, structs.DesiredTransition{
		Migrate:           pointer.Of(true),
		MigrateDatacenter: pointer.Of("dc2"),
	})
	plan := processMigrateHint(t, h, job, prev.ID, alloc)

	must.Len(t, 1, plan.NodeUpdate[prev.ID])
	placed := migrateHintPlaced(plan)
	must.MapLen(t, 1, placed)
	must.Eq(t, target.ID, placed[alloc.Name].NodeID)
}

// TestServiceSched_MigrateHint_OnlyItsReplacement asserts that the hint holds
// only the replacement of the allocation that carries it: when that
// replacement finds no node, another placement of the same group in the same
// evaluation is still tried, and not coalesced into the failure.
func TestServiceSched_MigrateHint_OnlyItsReplacement(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	drain := migrateHintDrainNode(t, h, "dc1")
	for range 3 {
		migrateHintNode(t, h, "dc1")
	}

	job := mock.Job()
	job.Datacenters = []string{"dc1", "dc2"}
	job.TaskGroups[0].Count = 2

	// web[0] is placed first (migrations go in name order); its hint names
	// a datacenter without nodes.
	hinted := migrateHintAlloc(job, drain, 0, structs.DesiredTransition{
		Migrate:           pointer.Of(true),
		MigrateDatacenter: pointer.Of("dc2"),
	})
	plain := migrateHintAlloc(job, drain, 1, structs.DesiredTransition{
		Migrate: pointer.Of(true),
	})
	plan := processMigrateHint(t, h, job, drain.ID, hinted, plain)

	placed := migrateHintPlaced(plan)
	must.MapLen(t, 1, placed)
	must.NotNil(t, placed[plain.Name])
	must.Eq(t, plain.ID, placed[plain.Name].PreviousAllocation)

	// The hinted replacement is blocked, and its failure names the hint.
	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, structs.EvalStatusBlocked, h.CreateEvals[0].Status)
	metrics := h.Evals[0].FailedTGAllocs[job.TaskGroups[0].Name]
	must.NotNil(t, metrics)
	must.Eq(t, 3, metrics.ConstraintFiltered["migrate hint: datacenter dc2"])
}

// TestMigrateHintFilter asserts the filter and the name of each form of the
// placement hint.
func TestMigrateHintFilter(t *testing.T) {
	ci.Parallel(t)

	dc1 := mock.Node()
	dc1.Datacenter = "dc1"
	dc2 := mock.Node()
	dc2.Datacenter = "dc2"

	withHint := func(dc, node string) *structs.Allocation {
		alloc := mock.Alloc()
		alloc.DesiredTransition.Migrate = pointer.Of(true)
		if dc != "" {
			alloc.DesiredTransition.MigrateDatacenter = pointer.Of(dc)
		}
		if node != "" {
			alloc.DesiredTransition.MigrateNode = pointer.Of(node)
		}
		return alloc
	}

	cases := []struct {
		name     string
		prev     *structs.Allocation
		wantName string
		admits   []*structs.Node
		excludes []*structs.Node
	}{
		{name: "nil allocation"},
		{name: "no hint", prev: withHint("", "")},
		{
			name:     "datacenter",
			prev:     withHint("dc2", ""),
			wantName: "migrate hint: datacenter dc2",
			admits:   []*structs.Node{dc2},
			excludes: []*structs.Node{dc1},
		},
		{
			name:     "node",
			prev:     withHint("", dc1.ID),
			wantName: "migrate hint: node " + dc1.ID,
			admits:   []*structs.Node{dc1},
			excludes: []*structs.Node{dc2},
		},
		{
			name:     "both must hold",
			prev:     withHint("dc2", dc1.ID),
			wantName: "migrate hint: datacenter dc2, node " + dc1.ID,
			excludes: []*structs.Node{dc1, dc2},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			filter, name := migrateHintFilter(tc.prev)
			must.Eq(t, tc.wantName, name)
			if tc.wantName == "" {
				must.Nil(t, filter)
				return
			}
			for _, n := range tc.admits {
				must.True(t, filter(n), must.Sprintf("node in %s", n.Datacenter))
			}
			for _, n := range tc.excludes {
				must.False(t, filter(n), must.Sprintf("node in %s", n.Datacenter))
			}
		})
	}
}

// TestGenericScheduler_RecordFailedPlacement asserts how the failures of the
// placements of a group are recorded when some of them carry a migrate hint.
func TestGenericScheduler_RecordFailedPlacement(t *testing.T) {
	ci.Parallel(t)

	const hintDC2 = "migrate hint: datacenter dc2"
	tg := mock.Job().TaskGroups[0]
	s := &GenericScheduler{}

	// The first failure is recorded with its hint.
	hinted := &structs.AllocMetric{}
	s.recordFailedPlacement(tg, hinted, hintDC2)
	must.Eq(t, hinted, s.failedTGAllocs[tg.Name])
	must.Eq(t, hintDC2, s.failedTGHints[tg.Name])

	// It holds the placements with the same hint only.
	must.True(t, coalescesFailure(hintDC2, hintDC2))
	must.False(t, coalescesFailure(hintDC2, ""))
	must.False(t, coalescesFailure(hintDC2, "migrate hint: datacenter dc3"))

	// A failure under another hint counts into it.
	s.recordFailedPlacement(tg, &structs.AllocMetric{}, "migrate hint: datacenter dc3")
	must.Eq(t, hinted, s.failedTGAllocs[tg.Name])
	must.Eq(t, 1, hinted.CoalescedFailures)

	// A failure without a hint replaces it and holds every placement.
	general := &structs.AllocMetric{}
	s.recordFailedPlacement(tg, general, "")
	must.Eq(t, general, s.failedTGAllocs[tg.Name])
	must.Eq(t, "", s.failedTGHints[tg.Name])
	must.Eq(t, 2, general.CoalescedFailures)
	must.True(t, coalescesFailure("", hintDC2))
	must.True(t, coalescesFailure("", ""))
}
