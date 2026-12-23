// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"maps"
	"math/rand"
	"slices"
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

// TestPropertySet_KeptCounts: the counts that a property set keeps for a placement are, after
// each change of the plan, those that a new one calculates, for a spread over a value that
// many nodes have, over one of each node, and with targets.
func TestPropertySet_KeptCounts(t *testing.T) {
	ci.Parallel(t)

	targets := []string{"dc0", "dc2"}
	for seed := range int64(100) {
		random := rand.New(rand.NewSource(seed))
		c := newScoreCluster(t, 1000+int(seed), 8, datacenters(4))
		job := scoreJob("web", 20, 10, 10)
		anyNode := func() *structs.Node { return c.nodes[random.Intn(len(c.nodes))] }
		var nodes []*structs.Node
		for range random.Intn(12) {
			nodes = append(nodes, anyNode())
		}
		stored := c.running(job, nodes...)
		_, ctx := c.scoreStack(job)
		plan := ctx.Plan()

		newSets := func() []*propertySet {
			var sets []*propertySet
			for _, attribute := range []string{"${node.datacenter}", "${node.unique.id}", "${node.datacenter}"} {
				set := NewPropertySet(ctx, job)
				set.SetTargetAttribute(attribute, "web")
				sets = append(sets, set)
			}
			sets[2].SetTargetValues(targets)
			return sets
		}
		kept := newSets()
		for step := range 30 {
			switch random.Intn(5) {
			case 0: // a stop
				if len(stored) > 0 {
					plan.AppendStoppedAlloc(stored[0], "", "", "")
					stored = stored[1:]
				}
			case 1: // a stop that is taken back, as when a change in place is tried
				if len(stored) > 0 {
					plan.AppendStoppedAlloc(stored[0], "", "", "")
					for _, set := range kept {
						set.PopulateProposed()
						set.UsedCount(anyNode(), "web")
					}
					plan.PopUpdate(stored[0])
				}
			case 2: // a change in place
				if len(stored) > 0 {
					plan.AppendAlloc(stored[0].Copy(), nil)
					stored = stored[1:]
				}
			default: // a placement
				a := affinityAlloc(job, anyNode(), step, 10)
				a.ID = c.id()
				plan.AppendAlloc(a, nil)
			}
			for i, set := range newSets() {
				kept[i].PopulateProposed()
				msg := must.Sprintf("seed %d, step %d, set %d", seed, step, i)
				want := set.GetCombinedUseMap()
				for range 2 {
					node := anyNode()
					value, _ := getProperty(node, set.targetAttribute)
					if i == 2 && !slices.Contains(targets, value) {
						value = implicitTarget
					}
					_, problem, used := kept[i].UsedCount(node, "web")
					must.Eq(t, "", problem, msg)
					must.Eq(t, want[value], used, msg)
				}
				use := kept[i].combinedUse()
				must.Eq(t, want, use.byValue, msg)
				counts := slices.Sorted(maps.Values(want))
				if len(counts) == 0 {
					counts = []uint64{0}
				}
				must.Eq(t, counts[0], use.smallest, msg)
				must.Eq(t, counts[len(counts)-1], use.largest, msg)
			}
		}
	}

	// Other targets make other values of the same counts
	c := newScoreCluster(t, 2000, 4, datacenters(4))
	job := scoreJob("web", 4, 10, 10)
	c.running(job, c.nodes...)
	_, ctx := c.scoreStack(job)
	set := NewPropertySet(ctx, job)
	set.SetTargetAttribute("${node.datacenter}", "web")
	must.MapLen(t, 4, set.combinedUse().byValue)
	set.SetTargetValues(targets)
	must.Eq(t, map[string]uint64{"dc0": 1, "dc2": 1, "*": 2}, set.combinedUse().byValue)
}
