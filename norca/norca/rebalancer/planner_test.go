// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/shoenig/test/must"
)

// node builds a node of the pool "default" whose Used is the sum of allocs.
func node(id, dc string, capCPU, capMem int64, allocs ...*Alloc) *Node {
	n := &Node{
		ID:         id,
		Name:       id + "-name",
		Datacenter: dc,
		Pool:       "default",
		Capacity:   Resources{CPU: capCPU, MemoryMB: capMem},
		Allocs:     allocs,
		Raw:        &structs.Node{ID: id, Name: id + "-name", Datacenter: dc, NodePool: "default"},
	}
	for _, a := range allocs {
		n.Used.CPU += a.Resources.CPU
		n.Used.MemoryMB += a.Resources.MemoryMB
	}
	return n
}

// movable builds an allocation of a service job that may run anywhere.
func movable(id string, cpu, mem int64) *Alloc {
	return &Alloc{
		ID:          id,
		Namespace:   "default",
		JobID:       "web",
		Group:       "web",
		Resources:   Resources{CPU: cpu, MemoryMB: mem},
		Datacenters: []string{"*"},
	}
}

// staying builds a system allocation, which stays on its node.
func staying(id string, cpu, mem int64) *Alloc {
	a := movable(id, cpu, mem)
	a.JobID = "sys"
	a.Group = "sys"
	a.Stays = true
	return a
}

// dcUnit builds the unit default x dc1 with the datacenter scope.
func dcUnit(nodes ...*Node) *Unit {
	return &Unit{Pool: "default", Datacenter: "dc1", Scope: ScopeDatacenter, Nodes: nodes}
}

// testPlanner returns a planner on the default configuration changed by mut.
func testPlanner(mut func(*Config)) *Planner {
	c := DefaultConfig()
	if mut != nil {
		mut(c)
	}
	return &Planner{Config: c}
}

// mustPlan returns the answer of Plan, which must have no error.
func mustPlan(t *testing.T, p *Planner, u *Unit) (*Plan, []Skip) {
	t.Helper()
	plan, skips, err := p.Plan(context.Background(), u)
	must.NoError(t, err)
	return plan, skips
}

// mustEvaluate returns the answer of evaluate for no blocked work, with the plan
// that comes with some refusals. It must have no error.
func mustEvaluate(t *testing.T, p *Planner, u *Unit, candidate *Node) (*Plan, Refusal) {
	t.Helper()
	plan, refusal, err := p.evaluate(context.Background(), newWorkingUnit(u), candidate, p.NewSimulation, nil, nil)
	must.NoError(t, err)
	return plan, refusal
}

// mustSimulate returns the answer of Simulate, which must have no error.
func mustSimulate(t *testing.T, p *Planner, u *Unit, candidate *Node) (*Plan, Refusal) {
	t.Helper()
	plan, refusal, err := p.Simulate(context.Background(), u, candidate)
	must.NoError(t, err)
	return plan, refusal
}

// fakeSimulation is a scripted simulation that records its calls. It stands
// for the simulations of all candidates of a planner (use).
type fakeSimulation struct {
	// scores are the scores by node ID, 0 for a node without one.
	scores map[string]float64

	// refuse returns why the node does not suit the allocation, "" if it
	// does. Nil refuses nothing.
	refuse func(allocID, nodeID string) string

	// begin are the errors of Begin by allocation ID.
	begin map[string]error

	// current are the parts of the score of an allocation where it runs, by
	// its ID. An allocation without them is not feasible there.
	current map[string]map[string]float64

	// currentErr is the error of Current.
	currentErr error

	// parts are the parts of the score on a target by node ID.
	parts map[string]map[string]float64

	// onCheck, when set, runs in every On.
	onCheck func()

	alloc   string   // the allocation of the last Begin, or the key of the work of BeginGroup
	moved   bool     // whether it was placed: its check is not valid any more
	checks  []Move   // the calls of On
	placed  []Move   // the calls of Place
	vacated []string // the allocations of Vacate
}

// use makes the simulation that of p.
func (f *fakeSimulation) use(p *Planner) *Planner {
	p.NewSimulation = func() Simulation { return f }
	return p
}

func (f *fakeSimulation) Begin(a *Alloc) error {
	f.alloc, f.moved = a.ID, false
	return f.begin[a.ID]
}

func (f *fakeSimulation) BeginGroup(w *BlockedWork) error {
	f.alloc, f.moved = w.Key(), false
	return f.begin[f.alloc]
}

func (f *fakeSimulation) Vacate(allocs ...*Alloc) {
	for _, a := range allocs {
		f.vacated = append(f.vacated, a.ID)
	}
}

func (f *fakeSimulation) Clone() Simulation { return f }

func (f *fakeSimulation) Current() (scheduler.Placement, error) {
	if f.moved {
		return scheduler.Placement{}, errors.New("Current after Place")
	}
	parts, ok := f.current[f.alloc]
	return scheduler.Placement{Feasible: ok, Parts: parts}, f.currentErr
}

func (f *fakeSimulation) On(target *Node) scheduler.Placement {
	f.checks = append(f.checks, Move{AllocID: f.alloc, TargetNodeID: target.ID})
	if f.onCheck != nil {
		f.onCheck()
	}
	if f.refuse != nil {
		if reason := f.refuse(f.alloc, target.ID); reason != "" {
			return scheduler.Placement{NodeID: target.ID, Reason: reason}
		}
	}
	return scheduler.Placement{NodeID: target.ID, Feasible: true, Score: f.scores[target.ID], Parts: f.parts[target.ID]}
}

func (f *fakeSimulation) Place(p scheduler.Placement) error {
	f.moved = true
	f.placed = append(f.placed, Move{AllocID: f.alloc, TargetNodeID: p.NodeID})
	return nil
}

func mustFrag(t *testing.T, want, got Frag) {
	t.Helper()
	must.InDelta(t, want.CPU, got.CPU, 0.001, must.Sprintf("CPU of %+v", got))
	must.InDelta(t, want.Memory, got.Memory, 0.001, must.Sprintf("memory of %+v", got))
}

// perDimensionUnit is the unit of the per dimension case: n4 is the only
// candidate, with two movable allocations of 100/350.
func perDimensionUnit() *Unit {
	return dcUnit(
		node("n1", "dc1", 2000, 2000, staying("s1", 200, 700)),
		node("n2", "dc1", 2000, 2000, staying("s2", 200, 700)),
		node("n3", "dc1", 2000, 2000, staying("s3", 200, 700)),
		node("n4", "dc1", 2000, 2000, movable("a1", 100, 350), movable("a2", 100, 350)),
	)
}

// growsUnit is the unit where the drain of n4 makes a larger block of memory,
// but its work goes to n1, the node with the largest free block of CPU.
func growsUnit() *Unit {
	return dcUnit(
		node("n1", "dc1", 2000, 2000, staying("s1", 100, 900)),
		node("n2", "dc1", 2000, 2000, staying("s2", 1000, 1300)),
		node("n3", "dc1", 2000, 2000, staying("s3", 1000, 1300)),
		node("n4", "dc1", 2000, 2000, staying("s4", 700, 0), movable("m4", 100, 800)),
	)
}

func TestFragmentation(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name  string
		nodes []*Node
		want  Frag
	}{
		{
			name:  "no node",
			nodes: nil,
			want:  Frag{},
		},
		{
			name: "all free on one node",
			nodes: []*Node{
				node("n1", "dc1", 1000, 1000),
				node("n2", "dc1", 1000, 1000, staying("s2", 1000, 1000)),
			},
			want: Frag{CPU: 0, Memory: 0},
		},
		{
			name: "four nodes with 1000/1000 free each",
			nodes: []*Node{
				node("n1", "dc1", 2000, 2000, movable("a1", 1000, 1000)),
				node("n2", "dc1", 2000, 2000, movable("a2", 1000, 1000)),
				node("n3", "dc1", 2000, 2000, movable("a3", 1000, 1000)),
				node("n4", "dc1", 2000, 2000, movable("a4", 1000, 1000)),
			},
			want: Frag{CPU: 0.75, Memory: 0.75},
		},
		{
			name: "no free capacity",
			nodes: []*Node{
				node("n1", "dc1", 1000, 1000, movable("a1", 1000, 1000)),
				node("n2", "dc1", 1000, 1000, movable("a2", 1000, 1000)),
			},
			want: Frag{CPU: 0, Memory: 0},
		},
		{
			name: "used above capacity is no free capacity",
			nodes: []*Node{
				node("n1", "dc1", 1000, 1000, movable("a1", 1200, 1200)),
				node("n2", "dc1", 1000, 1000),
			},
			want: Frag{CPU: 0, Memory: 0},
		},
		{
			name: "CPU spread evenly and memory free on one node",
			nodes: []*Node{
				node("n1", "dc1", 2000, 2000, movable("a1", 1000, 0)),
				node("n2", "dc1", 2000, 2000, movable("a2", 1000, 2000)),
				node("n3", "dc1", 2000, 2000, movable("a3", 1000, 2000)),
				node("n4", "dc1", 2000, 2000, movable("a4", 1000, 2000)),
			},
			want: Frag{CPU: 0.75, Memory: 0},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Fragmentation(tc.nodes)
			mustFrag(t, tc.want, got)
			must.InDelta(t, max(tc.want.CPU, tc.want.Memory), got.Max(), 0.001)
		})
	}
}

func TestLargestFree(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, Resources{}, LargestFree(nil))
	must.Eq(t, Resources{CPU: 900, MemoryMB: 700}, LargestFree([]*Node{
		node("n1", "dc1", 1000, 1000, movable("a1", 100, 900)),
		node("n2", "dc1", 1000, 1000, movable("a2", 900, 300)),
	}), must.Sprint("each dimension by itself"))
	must.Eq(t, Resources{MemoryMB: 100}, LargestFree([]*Node{
		node("n1", "dc1", 1000, 1000, movable("a1", 1200, 900)),
	}), must.Sprint("used above capacity is no free capacity"))
}

func TestGrowth(t *testing.T) {
	ci.Parallel(t)

	// Each case drains its first node.
	cases := []struct {
		name  string
		nodes []*Node
		want  float64
	}{
		{
			name:  "equal nodes",
			nodes: []*Node{usedNode("n1", 0.4), usedNode("n2", 0.4), usedNode("n3", 0.4)},
			want:  0.4,
		},
		{
			name:  "the least used node has the largest block",
			nodes: []*Node{usedNode("n1", 0.1), usedNode("n2", 0.4)},
			want:  0.1,
		},
		{
			name:  "an empty node is there",
			nodes: []*Node{usedNode("n1", 0.4), node("n2", "dc1", 4000, 8000)},
			want:  0,
		},
		{
			name: "a smaller candidate",
			nodes: []*Node{
				node("n1", "dc1", 1000, 1000, movable("a1", 400, 400)),
				node("n2", "dc1", 4000, 4000, staying("s2", 3250, 3250)),
			},
			want: 0.25,
		},
		{
			name: "a candidate smaller than the largest block",
			nodes: []*Node{
				node("n1", "dc1", 1000, 1000, movable("a1", 400, 400)),
				node("n2", "dc1", 4000, 4000, staying("s2", 1000, 1000)),
			},
			want: 0,
		},
		{
			name: "a larger candidate",
			nodes: []*Node{
				node("n1", "dc1", 4000, 4000, movable("a1", 1000, 1000)),
				node("n2", "dc1", 1000, 1000),
			},
			want: 0.25,
		},
		{
			name: "a huge full node beside it",
			nodes: []*Node{
				usedNode("n1", 0.4), usedNode("n2", 0.4),
				node("huge", "dc1", 64000, 256000, staying("s", 63000, 252000)),
			},
			want: 0.4,
		},
		{
			name: "system work stays",
			nodes: []*Node{
				node("n1", "dc1", 2000, 2000, staying("s1", 500, 500), movable("a1", 600, 600)),
				node("n2", "dc1", 2000, 2000, staying("s2", 1000, 1000)),
			},
			want: 0.25,
		},
		{
			name: "only memory grows",
			nodes: []*Node{
				node("n1", "dc1", 2000, 2000, movable("a1", 600, 600)),
				node("n2", "dc1", 2000, 2000, staying("s2", 0, 1000)),
			},
			want: 0.3,
		},
		{
			name: "only CPU grows",
			nodes: []*Node{
				node("n1", "dc1", 2000, 2000, movable("a1", 600, 600)),
				node("n2", "dc1", 2000, 2000, staying("s2", 1000, 0)),
			},
			want: 0.3,
		},
		{
			name:  "no capacity",
			nodes: []*Node{node("n1", "dc1", 0, 0, movable("a1", 100, 100)), node("n2", "dc1", 0, 0)},
			want:  0,
		},
		{
			name: "an overcommitted node has no free capacity",
			nodes: []*Node{
				node("n1", "dc1", 1000, 1000, movable("a1", 1500, 1500)),
				node("n2", "dc1", 1000, 1000, staying("s2", 1200, 1200)),
			},
			want: 1,
		},
		{
			name: "what stays is more than the node has",
			nodes: []*Node{
				node("n1", "dc1", 1000, 1000, staying("s1", 1200, 1200), movable("a1", 100, 100)),
				node("n2", "dc1", 1000, 1000, staying("s2", 1000, 1000)),
			},
			want: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.InDelta(t, tc.want, Growth(LargestFree(tc.nodes), tc.nodes[0]), 1e-9)
		})
	}
}

// afterMoves returns the nodes that stay in the unit of plan, with its moves
// made: all of them, or without the drained node when it leaves.
func afterMoves(nodes []*Node, plan *Plan, leaves bool) []*Node {
	target := map[string]string{}
	for _, m := range plan.Moves {
		target[m.AllocID] = m.TargetNodeID
	}
	byID := map[string]*Node{}
	var out []*Node
	for _, n := range nodes {
		if n.ID == plan.NodeID && leaves {
			continue
		}
		c := *n
		byID[n.ID] = &c
		out = append(out, &c)
	}
	for _, n := range nodes {
		for _, a := range n.Allocs {
			to := byID[target[a.ID]]
			if to == nil {
				continue
			}
			to.Used.CPU += a.Resources.CPU
			to.Used.MemoryMB += a.Resources.MemoryMB
			if from := byID[n.ID]; from != nil {
				from.Used.CPU -= a.Resources.CPU
				from.Used.MemoryMB -= a.Resources.MemoryMB
			}
		}
	}
	return out
}

// TestGrowth_MatchesSimulation checks on random units that Growth, which Plan
// reads before the simulation, is how much the largest free block grows in it,
// and what would_grow refuses: with an eligible node exactly the drains that
// raise the fragmentation of a dimension.
func TestGrowth_MatchesSimulation(t *testing.T) {
	ci.Parallel(t)

	eligible := testPlanner(func(c *Config) { c.MinImprovement = 0 })
	ineligible := testPlanner(func(c *Config) { c.AfterDrain = AfterDrainIneligible })
	rng := rand.New(rand.NewPCG(20, 26))
	drains, grew, shrank, removed, kept := 0, 0, 0, 0, 0
	for range 2000 {
		var nodes []*Node
		for i := range 3 + rng.IntN(10) {
			cpu, mem := int64(1000*(1+rng.IntN(8))), int64(1000*(1+rng.IntN(16)))
			var allocs []*Alloc
			for j := range rng.IntN(6) {
				a := movable(fmt.Sprintf("a%d-%d", i, j), 1+rng.Int64N(cpu/6), 1+rng.Int64N(mem/6))
				a.Stays = rng.IntN(5) == 0
				allocs = append(allocs, a)
			}
			nodes = append(nodes, node(fmt.Sprintf("n%02d", i), "dc1", cpu, mem, allocs...))
		}
		u := dcUnit(nodes...)
		before := LargestFree(nodes)
		for _, n := range nodes {
			plan, refusal := mustEvaluate(t, eligible, u, n)
			if plan == nil {
				continue // nothing to move, or no room
			}
			drains++

			after := LargestFree(afterMoves(nodes, plan, false))
			want := max(0,
				float64(after.CPU-before.CPU)/float64(n.Capacity.CPU),
				float64(after.MemoryMB-before.MemoryMB)/float64(n.Capacity.MemoryMB))
			must.InDelta(t, want, Growth(before, n), 1e-12)
			must.Eq(t, Growth(before, n), plan.Improvement)
			if want > 0 {
				grew++
			}

			fGrows := plan.After.CPU > plan.Before.CPU+1e-9 || plan.After.Memory > plan.Before.Memory+1e-9
			if want <= 1e-9 { // it gains nothing, which is looked at first
				must.Eq(t, KindLowImprovement, refusal.Kind)
			} else {
				must.Eq(t, fGrows, refusal.Kind == KindWouldGrow, must.Sprintf("%v -> %v: %+v", plan.Before, plan.After, refusal))
			}
			if fGrows {
				shrank++
			}

			plan, refusal = mustEvaluate(t, ineligible, u, n)
			stay := slices.DeleteFunc(slices.Clone(nodes), func(o *Node) bool { return o.ID == n.ID })
			before, after := LargestFree(stay), LargestFree(afterMoves(nodes, plan, true))
			shrinks := after.CPU < before.CPU || after.MemoryMB < before.MemoryMB
			must.Eq(t, shrinks, refusal.Kind == KindWouldGrow)
			must.Eq(t, 0.0, plan.Improvement)
			if shrinks {
				kept++
			} else {
				removed++
			}
		}
	}
	for name, n := range map[string]int{"drains": drains, "grew": grew, "shrank": shrank, "removed": removed, "kept": kept} {
		must.Greater(t, 100, n, must.Sprint(name)) // the units cover every case
	}
}

func TestPlan_BelowThreshold(t *testing.T) {
	ci.Parallel(t)

	u := dcUnit(
		node("n1", "dc1", 1000, 1000, movable("a1", 400, 400)),
		node("n2", "dc1", 1000, 1000, movable("a2", 600, 600)),
	)
	plan, skips := mustPlan(t, testPlanner(nil), u)

	must.Nil(t, plan)
	must.Eq(t, []Skip{{
		NodePool:   "default",
		Datacenter: "dc1",
		Kind:       KindBelowThreshold,
		Reason:     "fragmentation 0.400 below threshold 0.500",
	}}, skips)
}

func TestPlan_CandidateOrder(t *testing.T) {
	ci.Parallel(t)

	full := func() []Skip {
		return []Skip{
			{NodePool: "default", Datacenter: "dc1", NodeID: "n3", NodeName: "n3-name", Kind: KindUtilization, Reason: "utilization 0.85 above max_candidate_utilization 0.40"},
			{NodePool: "default", Datacenter: "dc1", NodeID: "n4", NodeName: "n4-name", Kind: KindUtilization, Reason: "utilization 0.85 above max_candidate_utilization 0.40"},
		}
	}

	t.Run("lower utilization first", func(t *testing.T) {
		u := dcUnit(
			node("n1", "dc1", 2000, 2000, movable("a1", 600, 600)),
			node("n2", "dc1", 2000, 2000, movable("a2", 400, 400)),
			node("n3", "dc1", 2000, 2000, staying("s3", 1700, 1700)),
			node("n4", "dc1", 2000, 2000, staying("s4", 1700, 1700)),
		)
		plan, skips := mustPlan(t, testPlanner(nil), u)

		must.NotNil(t, plan)
		must.Eq(t, "n2", plan.NodeID)
		must.InDelta(t, 0.20, plan.Utilization, 0.001)
		must.Eq(t, []Move{{AllocID: "a2", TargetNodeID: "n1"}}, plan.Moves)
		must.Eq(t, full(), skips)
	})

	t.Run("equal utilization takes the lower ID", func(t *testing.T) {
		u := dcUnit(
			node("n2", "dc1", 2000, 2000, movable("a2", 400, 400)),
			node("n1", "dc1", 2000, 2000, movable("a1", 400, 400)),
			node("n3", "dc1", 2000, 2000, staying("s3", 1700, 1700)),
			node("n4", "dc1", 2000, 2000, staying("s4", 1700, 1700)),
		)
		plan, skips := mustPlan(t, testPlanner(nil), u)

		must.NotNil(t, plan)
		must.Eq(t, "n1", plan.NodeID)
		must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: "n2"}}, plan.Moves)
		must.Eq(t, full(), skips)
	})
}

func TestPlan_ImprovementPerDimension(t *testing.T) {
	ci.Parallel(t)

	p := testPlanner(func(c *Config) { c.MinImprovement = 0.1 })
	plan, _ := mustPlan(t, p, perDimensionUnit())

	must.NotNil(t, plan)
	must.Eq(t, "n4", plan.NodeID)
	must.Eq(t, "n4-name", plan.NodeName)
	must.Eq(t, "default", plan.NodePool)
	must.Eq(t, "dc1", plan.Datacenter)
	must.Eq(t, ScopeDatacenter, plan.Scope)
	must.InDelta(t, 0.35, plan.Utilization, 0.001)
	mustFrag(t, Frag{CPU: 0.75, Memory: 0.75}, plan.Before)
	mustFrag(t, Frag{CPU: 0.722, Memory: 0.615}, plan.After)
	must.Eq(t, []Move{
		{AllocID: "a1", TargetNodeID: "n1"},
		{AllocID: "a2", TargetNodeID: "n1"},
	}, plan.Moves)

	// n4 gives 2000 MB in one block instead of 1300 MB, and 2000 MHz instead
	// of 1800 MHz: the memory dimension carries the plan. F hardly drops.
	must.InDelta(t, 0.35, plan.Improvement, 1e-9)
	must.InDelta(t, 0.028, plan.Before.Max()-plan.After.Max(), 0.001)
	must.Less(t, p.Config.MinImprovement, plan.Before.Max()-plan.After.Max())
}

// usedNode is a node of 4000 MHz and 8000 MB of which 4 allocations use the
// share used.
func usedNode(id string, used float64) *Node {
	var allocs []*Alloc
	for i := range 4 {
		allocs = append(allocs, movable(fmt.Sprintf("%s-a%d", id, i), int64(used*1000), int64(used*2000)))
	}
	return node(id, "dc1", 4000, 8000, allocs...)
}

// TestPlan_ImprovementAnyUnitSize checks that the improvement of a drain does
// not depend on how many nodes the unit has.
func TestPlan_ImprovementAnyUnitSize(t *testing.T) {
	ci.Parallel(t)

	for _, size := range []int{4, 7, 20, 1000} {
		t.Run(fmt.Sprintf("%d nodes", size), func(t *testing.T) {
			var nodes []*Node
			for i := range size {
				nodes = append(nodes, usedNode(fmt.Sprintf("n%04d", i), 0.4))
			}

			plan, skips := mustPlan(t, testPlanner(nil), dcUnit(nodes...))

			must.NotNil(t, plan, must.Sprintf("%d skips, first %+v", len(skips), skips[:min(len(skips), 1)]))
			must.Eq(t, "n0000", plan.NodeID)
			must.InDelta(t, 0.4, plan.Improvement, 1e-9)
		})
	}
}

func TestPlan_ImprovementGrows(t *testing.T) {
	ci.Parallel(t)

	t.Run("eligible", func(t *testing.T) {
		p := testPlanner(nil)
		u := growsUnit()

		plan, skips := mustPlan(t, p, u)
		must.Nil(t, plan)
		must.SliceContains(t, skips, Skip{NodePool: "default", Datacenter: "dc1", NodeID: "n4", NodeName: "n4-name", Kind: KindWouldGrow, Reason: "the largest free block of CPU would shrink", Simulated: true})

		refused, refusal := mustEvaluate(t, p, u, u.Nodes[3])
		must.Eq(t, Refusal{KindWouldGrow, "the largest free block of CPU would shrink"}, refusal)
		must.NotNil(t, refused)
		must.InDelta(t, 0.4, refused.Improvement, 1e-9, must.Sprint("the gain of memory does not pay for the loss of CPU"))
		mustFrag(t, Frag{CPU: 0.627, Memory: 0.676}, refused.Before)
		mustFrag(t, Frag{CPU: 0.647, Memory: 0.459}, refused.After)
		must.Eq(t, []Move{{AllocID: "m4", TargetNodeID: "n1"}}, refused.Moves)
	})

	t.Run("ineligible", func(t *testing.T) {
		p := testPlanner(func(c *Config) { c.AfterDrain = AfterDrainIneligible })
		u := growsUnit()

		// n1 keeps the largest free block of CPU of the nodes that stay, and
		// the work of n4 takes from it, although the fragmentation falls.
		plan, skips := mustPlan(t, p, u)
		must.Nil(t, plan)
		must.SliceContains(t, skips, Skip{NodePool: "default", Datacenter: "dc1", NodeID: "n4", NodeName: "n4-name", Kind: KindWouldGrow, Reason: "the largest free block of CPU would shrink", Simulated: true})

		refused, refusal := mustEvaluate(t, p, u, u.Nodes[3])
		must.Eq(t, Refusal{KindWouldGrow, "the largest free block of CPU would shrink"}, refusal)
		mustFrag(t, Frag{CPU: 0.627, Memory: 0.676}, refused.Before)
		mustFrag(t, Frag{CPU: 0.526, Memory: 0.588}, refused.After)
		must.Eq(t, []Move{{AllocID: "m4", TargetNodeID: "n1"}}, refused.Moves)
		must.Eq(t, 0.0, refused.Improvement)
	})
}

// TestEvaluate_WouldGrowOvercommitted checks the rule of the largest free block
// with a candidate that uses more CPU than it has: it counts as full, before
// the drain and after it.
func TestEvaluate_WouldGrowOvercommitted(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name        string
		candidate   *Node
		want        Refusal
		improvement float64
	}{
		{
			// Of CPU, n2 has 1500 MHz free now and 1400 after the drain, n3
			// 1400 and n1 none. Memory gains: 1900 MB instead of 1500.
			name:      "overcommitted after the drain too",
			candidate: node("n1", "dc1", 2000, 2000, staying("s1", 2100, 100), movable("m1", 100, 700)),
			want:      Refusal{KindWouldGrow, "the largest free block of CPU would shrink"}, improvement: 0.2,
		},
		{
			// Its 2000 MHz are free after the drain, more than the 1500 of n2.
			name:      "overcommitted until the drain",
			candidate: node("n1", "dc1", 2000, 2000, movable("m1", 1100, 700), movable("m2", 1000, 200)),
			want:      Refusal{}, improvement: 0.25,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := dcUnit(
				tc.candidate,
				node("n2", "dc1", 2000, 2000, staying("s2", 500, 500)),
				node("n3", "dc1", 2000, 2000, staying("s3", 600, 1800)),
			)

			plan, refusal := mustEvaluate(t, testPlanner(func(c *Config) { c.MaxTargetUtilization = 1 }), u, tc.candidate)

			must.Eq(t, tc.want, refusal)
			must.NotNil(t, plan)
			must.InDelta(t, tc.improvement, plan.Improvement, 1e-9)
		})
	}
}

func TestPlan_RespectsMaxTargetUtilization(t *testing.T) {
	ci.Parallel(t)

	u := dcUnit(
		node("n1", "dc1", 2000, 2000, movable("a1", 200, 200)),
		node("n2", "dc1", 2000, 2000, staying("s2", 1600, 1600)),
	)

	// The move would fill n2 to 0.9, above the default 0.85.
	plan, skips := mustPlan(t, testPlanner(func(c *Config) { c.FragmentationThreshold = 0.1 }), u)
	must.Nil(t, plan)
	must.Eq(t, []Skip{
		{NodePool: "default", Datacenter: "dc1", NodeID: "n2", NodeName: "n2-name", Kind: KindUtilization, Reason: "utilization 0.80 above max_candidate_utilization 0.40"},
		{NodePool: "default", Datacenter: "dc1", NodeID: "n1", NodeName: "n1-name", Kind: KindNoFit, Reason: "allocation a1 fits no other node", Simulated: true},
	}, skips)

	// At 0.9 the same move fits.
	p := testPlanner(func(c *Config) {
		c.MaxTargetUtilization = 0.9
		c.MinImprovement = 0.05
	})
	plan, refusal := mustEvaluate(t, p, u, u.Nodes[0])
	must.Eq(t, Refusal{}, refusal)
	must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: "n2"}}, plan.Moves)
}

// TestEvaluate_RefusesANodeOutsideTheUnit checks that evaluate refuses a
// candidate that is not a node of the unit: the simulation would count the
// work of another unit on its targets.
func TestEvaluate_RefusesANodeOutsideTheUnit(t *testing.T) {
	ci.Parallel(t)

	u := dcUnit(
		node("n1", "dc1", 2000, 2000, movable("a1", 200, 200)),
		node("n2", "dc1", 2000, 2000, movable("a2", 1000, 1000)),
	)
	p := testPlanner(func(c *Config) { c.MinImprovement = 0.05 })

	plan, refusal := mustEvaluate(t, p, u, u.Nodes[0])
	must.Eq(t, Refusal{}, refusal)
	must.NotNil(t, plan)

	for name, candidate := range map[string]*Node{
		"a node of another datacenter": node("x1", "dc2", 2000, 2000, movable("ax", 200, 200)),
		"a node of another pool": func() *Node {
			n := node("x2", "dc1", 2000, 2000, movable("ax", 200, 200))
			n.Pool, n.Raw.NodePool = "web", "web"
			return n
		}(),
	} {
		plan, refusal := mustEvaluate(t, p, u, candidate)
		must.Nil(t, plan, must.Sprint(name))
		must.Eq(t, Refusal{KindNotInUnit, "node " + candidate.ID + " is not a node of the unit default/dc1"}, refusal, must.Sprint(name))
	}
}

func TestPlan_IneligibleMode(t *testing.T) {
	ci.Parallel(t)

	t.Run("the candidate leaves the unit", func(t *testing.T) {
		u := func() *Unit {
			return dcUnit(
				node("n1", "dc1", 2000, 2000, staying("s1", 1000, 1000)),
				node("n2", "dc1", 2000, 2000, staying("s2", 1000, 1000)),
				node("n3", "dc1", 2000, 2000, staying("s3", 1000, 1000)),
				node("n4", "dc1", 1000, 1000, movable("a4", 100, 100)),
			)
		}

		// Kept in the unit, the emptied n4 has no larger block than the others.
		plan, skips := mustPlan(t, testPlanner(nil), u())
		must.Nil(t, plan)
		must.SliceContains(t, skips, Skip{NodePool: "default", Datacenter: "dc1", NodeID: "n4", NodeName: "n4-name", Kind: KindLowImprovement,
			Reason: "expected improvement 0.000 below min_improvement 0.100"})

		plan, _ = mustPlan(t, testPlanner(func(c *Config) { c.AfterDrain = AfterDrainIneligible }), u())
		must.NotNil(t, plan)
		must.Eq(t, "n4", plan.NodeID)
		mustFrag(t, Frag{CPU: 0.744, Memory: 0.744}, plan.Before)
		mustFrag(t, Frag{CPU: 0.655, Memory: 0.655}, plan.After)
		must.Eq(t, []Move{{AllocID: "a4", TargetNodeID: "n1"}}, plan.Moves)
	})

	t.Run("a node with the largest free block may leave", func(t *testing.T) {
		u := dcUnit(
			node("n1", "dc1", 2000, 2000, staying("s1", 1000, 1000)),
			node("n2", "dc1", 2000, 2000, staying("s2", 1000, 1000)),
			node("n3", "dc1", 2000, 2000, staying("s3", 1000, 1000)),
			node("n4", "dc1", 2000, 4000, movable("a4", 100, 100)),
		)
		p := testPlanner(func(c *Config) { c.AfterDrain = AfterDrainIneligible })

		// Its own block counts neither before nor after. n2 and n3 keep the
		// largest one of the nodes that stay.
		plan, _ := mustPlan(t, p, u)
		must.NotNil(t, plan)
		must.Eq(t, "n4", plan.NodeID)
		must.Eq(t, []Move{{AllocID: "a4", TargetNodeID: "n1"}}, plan.Moves)
		mustFrag(t, Frag{CPU: 0.612, Memory: 0.435}, plan.Before)
		mustFrag(t, Frag{CPU: 0.655, Memory: 0.655}, plan.After)
		must.Eq(t, 0.0, plan.Improvement)
	})

	t.Run("the last largest block of memory is kept", func(t *testing.T) {
		u := dcUnit(
			node("n1", "dc1", 2000, 2000, staying("s1", 1000, 900)),
			node("n2", "dc1", 2000, 2000, staying("s2", 1000, 1700)),
			node("n3", "dc1", 2000, 2000, staying("s3", 1000, 1700)),
			node("n4", "dc1", 2000, 2000, movable("a4", 100, 300)),
		)
		p := testPlanner(func(c *Config) { c.AfterDrain = AfterDrainIneligible })

		_, refusal := mustEvaluate(t, p, u, u.Nodes[3])
		must.Eq(t, Refusal{KindWouldGrow, "the largest free block of memory would shrink"}, refusal)
	})
}

// TestPlan_IneligibleRemovesTheLightNode checks that the node most worth
// removing leaves a unit of any size: its own free capacity is no reason to
// keep it.
func TestPlan_IneligibleRemovesTheLightNode(t *testing.T) {
	ci.Parallel(t)

	for _, size := range []int{3, 10, 100} {
		t.Run(fmt.Sprintf("%d nodes", size), func(t *testing.T) {
			nodes := []*Node{usedNode("light", 0.1)}
			for i := range size - 1 {
				nodes = append(nodes, usedNode(fmt.Sprintf("n%04d", i), []float64{0.5, 0.6}[i%2]))
			}

			plan, skips := mustPlan(t, testPlanner(func(c *Config) { c.AfterDrain = AfterDrainIneligible }), dcUnit(nodes...))

			must.NotNil(t, plan, must.Sprintf("%+v", skips))
			must.Eq(t, "light", plan.NodeID)
			must.Eq(t, 0.0, plan.Improvement)
		})
	}
}

func TestPlan_StayingAllocs(t *testing.T) {
	ci.Parallel(t)

	u := dcUnit(
		node("n1", "dc1", 2000, 2000, staying("s1", 600, 600)),
		node("n2", "dc1", 2000, 2000, staying("s2", 600, 600)),
		node("n3", "dc1", 2000, 2000, staying("s3", 600, 600)),
		node("n4", "dc1", 2000, 2000, staying("s4", 100, 100), movable("a4", 600, 600)),
	)
	p := testPlanner(func(c *Config) { c.MinImprovement = 0.05 })

	plan, skips := mustPlan(t, p, u)
	must.NotNil(t, plan)
	must.Eq(t, "n4", plan.NodeID)
	must.Eq(t, []Move{{AllocID: "a4", TargetNodeID: "n1"}}, plan.Moves)

	// The system allocation stays and counts in the expected state of n4.
	expected := Fragmentation([]*Node{
		node("n1", "dc1", 2000, 2000, staying("s1", 600, 600), movable("a4", 600, 600)),
		node("n2", "dc1", 2000, 2000, staying("s2", 600, 600)),
		node("n3", "dc1", 2000, 2000, staying("s3", 600, 600)),
		node("n4", "dc1", 2000, 2000, staying("s4", 100, 100)),
	})
	mustFrag(t, expected, plan.After)
	mustFrag(t, Frag{CPU: 0.655, Memory: 0.655}, plan.After)

	// The planner works on copies.
	must.Eq(t, Resources{CPU: 700, MemoryMB: 700}, u.Nodes[3].Used)
	must.Eq(t, Resources{CPU: 600, MemoryMB: 600}, u.Nodes[0].Used)

	// Nodes with only system allocations have nothing to move.
	for _, id := range []string{"n1", "n2", "n3"} {
		must.SliceContains(t, skips, Skip{NodePool: "default", Datacenter: "dc1", NodeID: id, NodeName: id + "-name", Kind: KindNoAllocation, Reason: "no allocation to move"})
	}
}

func TestPlan_RegionScopeTargets(t *testing.T) {
	ci.Parallel(t)

	dc1Only := movable("dc1only", 100, 300)
	dc1Only.Datacenters = []string{"dc1"}
	narrow := movable("narrow", 100, 200)
	narrow.Narrow = true
	free := movable("free", 100, 100)

	// The dc2 nodes are the tighter fit, so only the scope rules keep the
	// first two allocations in dc1.
	u := &Unit{Pool: "default", Datacenter: "*", Scope: ScopeRegion, Nodes: []*Node{
		node("n1", "dc1", 2000, 2000, dc1Only, narrow, free),
		node("n2", "dc1", 2000, 2000, staying("s2", 50, 50)),
		node("n3", "dc2", 2000, 2000, staying("s3", 800, 800)),
		node("n4", "dc2", 2000, 2000, staying("s4", 800, 800)),
	}}
	p := testPlanner(func(c *Config) {
		c.Scope = ScopeRegion
		c.MinImprovement = 0
	})

	plan, _ := mustPlan(t, p, u)
	must.NotNil(t, plan)
	must.Eq(t, "n1", plan.NodeID)
	must.Eq(t, "*", plan.Datacenter)
	must.Eq(t, ScopeRegion, plan.Scope)
	must.Eq(t, []Move{
		{AllocID: "dc1only", TargetNodeID: "n2"},
		{AllocID: "narrow", TargetNodeID: "n2"},
		{AllocID: "free", TargetNodeID: "n3"},
	}, plan.Moves)
	must.Eq(t, map[string]string{"narrow": "dc1"}, plan.Hints)
}

func TestPlan_DatacenterScopeHints(t *testing.T) {
	ci.Parallel(t)

	plan, _ := mustPlan(t, testPlanner(nil), perDimensionUnit())
	must.NotNil(t, plan)
	must.Eq(t, map[string]string{"a1": "dc1", "a2": "dc1"}, plan.Hints)
}

func TestPlan_NotCandidateStillTarget(t *testing.T) {
	ci.Parallel(t)

	u := perDimensionUnit()
	u.Nodes[0].NotCandidate, u.Nodes[0].NotCandidateKind = "protected", KindProtected

	plan, skips := mustPlan(t, testPlanner(nil), u)
	must.NotNil(t, plan)
	must.Eq(t, "n4", plan.NodeID)
	must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: "n1"}, {AllocID: "a2", TargetNodeID: "n1"}}, plan.Moves)
	must.SliceContains(t, skips, Skip{NodePool: "default", Datacenter: "dc1", NodeID: "n1", NodeName: "n1-name", Kind: KindProtected, Reason: "not a candidate: protected"})
}

func TestPlan_Deterministic(t *testing.T) {
	ci.Parallel(t)

	// Ties everywhere: n1..n3 fit equally, n4 and n5 have the same
	// utilization, and the allocations of each have the same size.
	u := perDimensionUnit()
	u.Nodes = append(u.Nodes, node("n5", "dc1", 2000, 2000, movable("b1", 100, 350), movable("b2", 100, 350)))
	p := testPlanner(nil)

	rng := rand.New(rand.NewPCG(6, 20))
	shuffle := func() {
		rng.Shuffle(len(u.Nodes), func(i, j int) { u.Nodes[i], u.Nodes[j] = u.Nodes[j], u.Nodes[i] })
		for _, n := range u.Nodes {
			rng.Shuffle(len(n.Allocs), func(i, j int) { n.Allocs[i], n.Allocs[j] = n.Allocs[j], n.Allocs[i] })
		}
	}

	shuffle()
	want, wantSkips := mustPlan(t, p, u)
	must.NotNil(t, want)
	must.Eq(t, "n4", want.NodeID)
	must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: "n1"}, {AllocID: "a2", TargetNodeID: "n1"}}, want.Moves)

	for range 20 {
		shuffle()
		got, gotSkips := mustPlan(t, p, u)
		must.Eq(t, want, got)
		must.Eq(t, wantSkips, gotSkips)
	}
}

// TestPlan_SkipKinds checks that every skip of the planner carries its kind,
// set where the reason is made, beside the unchanged text.
func TestPlan_SkipKinds(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		cfg    func(*Config)
		unit   func() *Unit
		nodeID string // "" for the skip of the unit
		kind   SkipKind
		reason string
	}{
		{
			name: "below the threshold",
			unit: func() *Unit {
				return dcUnit(
					node("n1", "dc1", 1000, 1000, movable("a1", 400, 400)),
					node("n2", "dc1", 1000, 1000, movable("a2", 600, 600)),
				)
			},
			kind: KindBelowThreshold, reason: "fragmentation 0.400 below threshold 0.500",
		},
		{
			name: "protected",
			unit: func() *Unit {
				u := perDimensionUnit()
				u.Nodes[0].NotCandidate, u.Nodes[0].NotCandidateKind = "protected", KindProtected
				return u
			},
			nodeID: "n1", kind: KindProtected, reason: "not a candidate: protected",
		},
		{
			name: "utilization",
			unit: func() *Unit {
				return dcUnit(
					node("n1", "dc1", 2000, 2000, movable("a1", 600, 600)),
					node("n2", "dc1", 2000, 2000, movable("a2", 400, 400)),
					node("n3", "dc1", 2000, 2000, staying("s3", 1700, 1700)),
				)
			},
			cfg:    func(c *Config) { c.FragmentationThreshold = 0.1 },
			nodeID: "n3", kind: KindUtilization, reason: "utilization 0.85 above max_candidate_utilization 0.40",
		},
		{
			name: "no allocation",
			unit: func() *Unit {
				return dcUnit(
					node("n1", "dc1", 2000, 2000, movable("a1", 600, 600)),
					node("n2", "dc1", 2000, 2000, movable("a2", 400, 400)),
					node("n3", "dc1", 2000, 2000, staying("s3", 100, 100)),
				)
			},
			cfg:    func(c *Config) { c.FragmentationThreshold = 0.1 },
			nodeID: "n3", kind: KindNoAllocation, reason: "no allocation to move",
		},
		{
			name: "no fit",
			unit: func() *Unit {
				return dcUnit(
					node("n1", "dc1", 2000, 2000, movable("a1", 200, 200)),
					node("n2", "dc1", 2000, 2000, staying("s2", 1600, 1600)),
				)
			},
			cfg:    func(c *Config) { c.FragmentationThreshold = 0.1 },
			nodeID: "n1", kind: KindNoFit, reason: "allocation a1 fits no other node",
		},
		{
			name: "low improvement",
			unit: func() *Unit {
				return dcUnit(
					node("n1", "dc1", 2000, 2000, staying("s1", 1000, 1000)),
					node("n2", "dc1", 2000, 2000, staying("s2", 1000, 1000)),
					node("n3", "dc1", 2000, 2000, staying("s3", 1000, 1000)),
					node("n4", "dc1", 1000, 1000, movable("a4", 100, 100)),
				)
			},
			nodeID: "n4", kind: KindLowImprovement, reason: "expected improvement 0.000 below min_improvement 0.100",
		},
		{
			name:   "would grow",
			unit:   growsUnit,
			nodeID: "n4", kind: KindWouldGrow, reason: "the largest free block of CPU would shrink",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, skips := mustPlan(t, testPlanner(tc.cfg), tc.unit())
			i := slices.IndexFunc(skips, func(s Skip) bool { return s.NodeID == tc.nodeID })
			must.GreaterEq(t, 0, i, must.Sprintf("a skip of %q in %+v", tc.nodeID, skips))
			must.Eq(t, tc.kind, skips[i].Kind)
			must.Eq(t, tc.reason, skips[i].Reason)
			if tc.nodeID != "" {
				must.Eq(t, tc.nodeID+"-name", skips[i].NodeName)
			}
		})
	}
}

// TestSimulate_NoAcceptance checks that Simulate gives the plan of a drain
// that evaluate refuses with would_grow, without a refusal and with the same
// numbers: the acceptance belongs to evaluate alone.
func TestSimulate_NoAcceptance(t *testing.T) {
	ci.Parallel(t)

	p := testPlanner(nil)
	u := growsUnit()

	refused, refusal := mustEvaluate(t, p, u, u.Nodes[3])
	must.Eq(t, KindWouldGrow, refusal.Kind)
	must.True(t, refusal.Refused())

	plan, refusal := mustSimulate(t, p, u, u.Nodes[3])
	must.False(t, refusal.Refused())
	must.NotNil(t, plan)
	must.Eq(t, refused.Before, plan.Before)
	must.Eq(t, refused.After, plan.After)
	must.Eq(t, refused.Moves, plan.Moves)

	t.Run("its own refusals", func(t *testing.T) {
		other := node("x1", "dc2", 2000, 2000, movable("ax", 200, 200))
		_, refusal := mustSimulate(t, p, u, other)
		must.Eq(t, KindNotInUnit, refusal.Kind)

		idle := dcUnit(
			node("n1", "dc1", 2000, 2000, movable("a1", 200, 200)),
			node("n2", "dc1", 2000, 2000, staying("s2", 100, 100)),
		)
		_, refusal = mustSimulate(t, p, idle, idle.Nodes[1])
		must.Eq(t, KindNoAllocation, refusal.Kind)

		full := dcUnit(
			node("n1", "dc1", 2000, 2000, movable("a1", 200, 200)),
			node("n2", "dc1", 2000, 2000, staying("s2", 1600, 1600)),
		)
		_, refusal = mustSimulate(t, p, full, full.Nodes[0])
		must.Eq(t, KindNoFit, refusal.Kind)
	})
}

// TestPlan_NotCandidateWithoutKind checks that a node whose NotCandidate is
// set but whose kind is not stays no candidate: the text decides, the kind
// only names it, and an empty kind falls back to KindProtected.
func TestPlan_NotCandidateWithoutKind(t *testing.T) {
	ci.Parallel(t)

	u := perDimensionUnit()
	for _, n := range u.Nodes {
		n.NotCandidate = "held by hand"
	}

	plan, skips := mustPlan(t, testPlanner(nil), u)

	must.Nil(t, plan)
	must.Len(t, len(u.Nodes), skips)
	for _, s := range skips {
		must.Eq(t, KindProtected, s.Kind)
		must.Eq(t, "not a candidate: held by hand", s.Reason)
	}
}

func TestSimulate_HighestScoreWins(t *testing.T) {
	ci.Parallel(t)

	// Best fit would take n1 for both.
	sim := &fakeSimulation{scores: map[string]float64{"n1": 0.2, "n2": 0.9, "n3": 0.5}}
	sim.refuse = func(allocID, nodeID string) string {
		if allocID == "a2" && nodeID == "n2" {
			return "distinct_hosts"
		}
		return ""
	}
	u := perDimensionUnit()

	plan, refusal := mustSimulate(t, sim.use(testPlanner(nil)), u, u.Nodes[3])

	must.Eq(t, Refusal{}, refusal)
	want := []Move{{AllocID: "a1", TargetNodeID: "n2"}, {AllocID: "a2", TargetNodeID: "n3"}}
	must.Eq(t, want, plan.Moves)
	must.Eq(t, want, sim.placed, must.Sprint("the simulation gets every move"))
	must.Len(t, 6, sim.checks, must.Sprint("each allocation is checked on every target"))
}

func TestSimulate_ScoreTieIsBestFit(t *testing.T) {
	ci.Parallel(t)

	// n2 is the tightest fit.
	unit := func() *Unit {
		return dcUnit(
			node("n1", "dc1", 2000, 2000, staying("s1", 200, 700)),
			node("n2", "dc1", 2000, 2000, staying("s2", 200, 800)),
			node("n3", "dc1", 2000, 2000, staying("s3", 200, 700)),
			node("n4", "dc1", 2000, 2000, movable("a1", 100, 350)),
		)
	}
	cases := []struct {
		name   string
		scores map[string]float64
		want   string
	}{
		{"equal scores", map[string]float64{"n1": 0.7, "n2": 0.7, "n3": 0.7}, "n2"},
		{"the first scores higher by less than 1e-9", map[string]float64{"n1": 0.7 + 5e-10, "n2": 0.7, "n3": 0.7}, "n2"},
		{"the last scores higher by less than 1e-9", map[string]float64{"n1": 0.7, "n2": 0.7, "n3": 0.7 + 5e-10}, "n2"},
		{"higher by more than 1e-9", map[string]float64{"n1": 0.7, "n2": 0.7, "n3": 0.7 + 5e-9}, "n3"},
		{"a tie of equal fits takes the lower ID", map[string]float64{"n1": 0.7, "n2": 0.1, "n3": 0.7}, "n1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := unit()
			plan, _ := mustSimulate(t, (&fakeSimulation{scores: tc.scores}).use(testPlanner(nil)), u, u.Nodes[3])
			must.NotNil(t, plan)
			must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: tc.want}}, plan.Moves)
		})
	}
}

func TestSimulate_UtilizationLimitOnTop(t *testing.T) {
	ci.Parallel(t)

	// The move would fill n1 to 0.9, and a1 fills n2 for a2.
	u := dcUnit(
		node("n1", "dc1", 2000, 2000, staying("s1", 1600, 1600)),
		node("n2", "dc1", 2000, 2000, staying("s2", 1400, 1400)),
		node("n3", "dc1", 2000, 2000, staying("s3", 100, 100)),
		node("n4", "dc1", 2000, 2000, movable("a1", 200, 200), movable("a2", 200, 200)),
	)
	sim := &fakeSimulation{scores: map[string]float64{"n1": 1, "n2": 0.9}}

	plan, _ := mustSimulate(t, sim.use(testPlanner(nil)), u, u.Nodes[3])

	must.NotNil(t, plan)
	must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: "n2"}, {AllocID: "a2", TargetNodeID: "n3"}}, plan.Moves)
	must.Eq(t, []Move{
		{AllocID: "a1", TargetNodeID: "n2"}, {AllocID: "a1", TargetNodeID: "n3"},
		{AllocID: "a2", TargetNodeID: "n3"},
	}, sim.checks, must.Sprint("a target over the limit is not checked"))
}

func TestSimulate_NoFitNamesReasons(t *testing.T) {
	ci.Parallel(t)

	u := dcUnit(
		node("n0", "dc1", 2000, 2000, movable("a1", 200, 200)),
		node("n1", "dc1", 2000, 2000),
		node("n2", "dc1", 2000, 2000),
		node("n3", "dc1", 2000, 2000),
		node("n4", "dc1", 2000, 2000),
		node("n5", "dc1", 2000, 2000, staying("s5", 1600, 1600)),
		node("n6", "dc1", 2000, 2000),
	)
	reasons := map[string]string{
		"n1": "distinct_hosts", "n2": "memory", "n3": "distinct_hosts",
		"n4": "devices: no devices match request", "n6": "distinct_hosts",
	}
	sim := &fakeSimulation{refuse: func(_, nodeID string) string { return reasons[nodeID] }}

	plan, refusal := mustSimulate(t, sim.use(testPlanner(nil)), u, u.Nodes[0])

	must.Nil(t, plan)
	must.Eq(t, Refusal{KindNoFit, "allocation a1 fits no other node: 6 nodes checked, " +
		"distinct_hosts (3), devices: no devices match request (1), max_target_utilization (1)"}, refusal)

	t.Run("no node in scope", func(t *testing.T) {
		a := movable("a1", 200, 200)
		a.Narrow = true
		u := &Unit{Pool: "default", Datacenter: "*", Scope: ScopeRegion, Nodes: []*Node{
			node("n1", "dc1", 2000, 2000, a),
			node("n2", "dc2", 2000, 2000),
		}}
		_, refusal := mustSimulate(t, (&fakeSimulation{}).use(testPlanner(nil)), u, u.Nodes[0])
		must.Eq(t, Refusal{KindNoFit, "allocation a1 fits no other node: 0 nodes checked"}, refusal)
	})
}

// TestSimulate_BeginErrors checks an allocation the scheduler would not
// replace: it refuses the candidate and is no error of the pass.
func TestSimulate_BeginErrors(t *testing.T) {
	ci.Parallel(t)

	boom := errors.New("boom")
	cases := []struct {
		name    string
		err     error
		want    Refusal
		wantErr error
	}{
		{
			name: "another version of the job",
			err:  scheduler.ErrNotCurrentVersion,
			want: Refusal{KindDeployment, "job default/web does not place its current version yet"},
		},
		{
			name: "no replacement",
			err:  scheduler.ErrNoPlacement,
			want: Refusal{KindNoFit, "allocation a1 fits no other node: job default/web places no replacement of it"},
		},
		{name: "a failed read", err: boom, wantErr: boom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := perDimensionUnit()
			sim := &fakeSimulation{begin: map[string]error{"a1": tc.err}}

			plan, refusal, err := sim.use(testPlanner(nil)).Simulate(context.Background(), u, u.Nodes[3])

			must.Nil(t, plan)
			must.Eq(t, tc.want, refusal)
			must.SliceEmpty(t, sim.checks)
			if tc.wantErr == nil {
				must.NoError(t, err)
			} else {
				must.ErrorIs(t, err, tc.wantErr)
			}
		})
	}
}

// TestPlanner_Canceled checks that a simulation stops before the next
// allocation once its context is canceled.
func TestPlanner_Canceled(t *testing.T) {
	ci.Parallel(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sim := &fakeSimulation{onCheck: cancel}

	plan, skips, err := sim.use(testPlanner(nil)).Plan(ctx, perDimensionUnit())

	must.ErrorIs(t, err, context.Canceled)
	must.Nil(t, plan)
	must.SliceEmpty(t, skips)
	must.Len(t, 3, sim.checks, must.Sprint("the targets of the first allocation"))
}

func TestPlan_CheapFilterFirst(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		unit *Unit
		want Skip
	}{
		{
			name: "below min_improvement",
			unit: dcUnit(
				node("n1", "dc1", 2000, 2000, staying("s1", 1000, 1000)),
				node("n2", "dc1", 2000, 2000, staying("s2", 1000, 1000)),
				node("n3", "dc1", 2000, 2000, staying("s3", 1000, 1000)),
				node("n4", "dc1", 1000, 1000, movable("a4", 100, 100)),
			),
			want: Skip{Kind: KindLowImprovement, Reason: "expected improvement 0.000 below min_improvement 0.100"},
		},
		{
			name: "no room",
			unit: dcUnit(
				node("n1", "dc1", 2000, 2000, staying("s1", 1600, 1600)),
				node("n2", "dc1", 2000, 2000, staying("s2", 1600, 1600)),
				node("n3", "dc1", 2000, 2000, staying("s3", 1600, 1600)),
				node("n4", "dc1", 2000, 2000, movable("a4", 200, 200)),
			),
			want: Skip{Kind: KindNoFit, Reason: "allocation a4 fits no other node", Simulated: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sim := &fakeSimulation{}
			p := sim.use(testPlanner(func(c *Config) { c.FragmentationThreshold = 0.1 }))

			plan, skips := mustPlan(t, p, tc.unit)

			must.Nil(t, plan)
			tc.want.NodePool, tc.want.Datacenter, tc.want.NodeID, tc.want.NodeName = "default", "dc1", "n4", "n4-name"
			must.SliceContains(t, skips, tc.want)
			must.SliceEmpty(t, sim.checks)
		})
	}
}

// TestPlan_LowImprovementBeforeSimulation checks that a drain without a gain is
// refused before any simulation: that of CPU and memory, where a4 fits no other
// node and the reason is the gain all the same, and that of the scheduler
// checks, where a4 fits n1 and only the gain keeps the simulation from starting.
func TestPlan_LowImprovementBeforeSimulation(t *testing.T) {
	ci.Parallel(t)

	u := dcUnit(
		node("n1", "dc1", 2000, 2000, staying("s1", 400, 400)),
		node("n2", "dc1", 2000, 2000, staying("s2", 1700, 1700)),
		node("n3", "dc1", 2000, 2000, staying("s3", 1700, 1700)),
		node("n4", "dc1", 4000, 1700, movable("a4", 1500, 300)),
	)
	for _, tc := range []struct {
		name string
		min  float64

		// maxTarget is max_target_utilization: a4 fills n1 to 0.95.
		maxTarget float64

		want        Refusal // the zero value for a plan
		simulations int
	}{
		// 4000 MHz free instead of 2500 MHz, 1700 MB instead of 1600 MB.
		{"no room, the gain is too small", 0.376, 0.85, Refusal{KindLowImprovement, "expected improvement 0.375 below min_improvement 0.376"}, 0},
		{"no room, the gain is enough", 0.375, 0.85, Refusal{KindNoFit, "allocation a4 fits no other node"}, 0},
		{"room, the gain is too small", 0.376, 1, Refusal{KindLowImprovement, "expected improvement 0.375 below min_improvement 0.376"}, 0},
		{"room, the gain is enough", 0.375, 1, Refusal{}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			simulations := 0
			p := testPlanner(func(c *Config) { c.MinImprovement, c.MaxTargetUtilization = tc.min, tc.maxTarget })
			p.NewSimulation = func() Simulation { simulations++; return &fakeSimulation{} }

			plan, skips := mustPlan(t, p, u)

			must.Eq(t, tc.simulations, simulations)
			if !tc.want.Refused() {
				must.NotNil(t, plan)
				must.Eq(t, "n4", plan.NodeID)
				return
			}
			must.Nil(t, plan)
			must.Eq(t, Skip{
				NodePool: "default", Datacenter: "dc1", NodeID: "n4", NodeName: "n4-name",
				Kind: tc.want.Kind, Reason: tc.want.Reason, Simulated: tc.want.Kind == KindNoFit,
			}, skips[len(skips)-1])
		})
	}
}

// twoCandidates is the unit perDimensionUnit with a second candidate n5, like
// n4.
func twoCandidates() *Unit {
	u := perDimensionUnit()
	u.Nodes = append(u.Nodes, node("n5", "dc1", 2000, 2000, movable("b1", 100, 350), movable("b2", 100, 350)))
	return u
}

func TestPlan_SimulationLimit(t *testing.T) {
	ci.Parallel(t)

	// a2 fits nowhere, so n4 is refused after 8 checks.
	refuse := func(allocID, _ string) string {
		if allocID == "a2" {
			return "memory"
		}
		return ""
	}
	refused := Skip{
		NodePool: "default", Datacenter: "dc1", NodeID: "n4", NodeName: "n4-name", Kind: KindNoFit,
		Reason: "allocation a2 fits no other node: 4 nodes checked, memory (4)", Simulated: true,
	}

	t.Run("reached by the first candidate", func(t *testing.T) {
		sim := &fakeSimulation{refuse: refuse}
		p := sim.use(testPlanner(nil))
		p.Budget = newBudget(1, 0)

		plan, skips := mustPlan(t, p, twoCandidates())

		must.Nil(t, plan)
		must.Len(t, 8, sim.checks, must.Sprint("the first candidate finishes"))
		must.Eq(t, []Skip{refused, {
			NodePool: "default", Datacenter: "dc1", NodeID: "n5", NodeName: "n5-name", Kind: KindSimulationLimit,
			Reason: "not simulated: the unit reached its limit of scheduler checks; a later pass simulates the node, " +
				"and norca operator rebalancer move -dry-run does it now",
		}}, skips[len(skips)-2:])
	})

	t.Run("not reached", func(t *testing.T) {
		sim := &fakeSimulation{refuse: refuse}

		plan, skips := mustPlan(t, sim.use(testPlanner(nil)), twoCandidates())

		must.NotNil(t, plan)
		must.Eq(t, "n5", plan.NodeID)
		must.Eq(t, refused, skips[len(skips)-1])
	})

	// n4 costs the 8 checks, and 100 each for the start of the checks of a1
	// and a2 and for the score of a1 on n4.
	t.Run("the start of the checks of an allocation counts", func(t *testing.T) {
		for budget, want := range map[int]string{308: "", 309: "n5"} {
			sim := &fakeSimulation{refuse: refuse}
			p := sim.use(testPlanner(nil))
			p.Budget = newBudget(budget, 0)

			plan, _ := mustPlan(t, p, twoCandidates())

			got := ""
			if plan != nil {
				got = plan.NodeID
			}
			must.Eq(t, want, got, must.Sprintf("budget %d", budget))
		}
	})

	// The score of a1 on n4 is asked for once it has a target; a2 has none.
	t.Run("the score on the node counts", func(t *testing.T) {
		for budget, want := range map[int]Refusal{
			308: {KindSimulationLimit, reasonUnitLimit + laterPass},
			309: {KindNoFit, "allocation b2 fits no other node: 4 nodes checked, memory (4)"},
		} {
			sim := &fakeSimulation{refuse: func(allocID, _ string) string {
				if allocID == "a2" || allocID == "b2" {
					return "memory"
				}
				return ""
			}}
			p := sim.use(testPlanner(nil))
			p.Budget = newBudget(budget, 0)

			_, skips := mustPlan(t, p, twoCandidates())

			last := skips[len(skips)-1]
			must.Eq(t, "n5", last.NodeID)
			must.Eq(t, want, Refusal{last.Kind, last.Reason}, must.Sprintf("budget %d", budget))
		}
	})

	t.Run("reached by a candidate refused before its first check", func(t *testing.T) {
		sim := &fakeSimulation{begin: map[string]error{"a1": scheduler.ErrNoPlacement}}
		p := sim.use(testPlanner(nil))
		p.Budget = newBudget(100, 0)

		plan, skips := mustPlan(t, p, twoCandidates())

		must.Nil(t, plan)
		must.SliceEmpty(t, sim.checks)
		must.Eq(t, KindSimulationLimit, skips[len(skips)-1].Kind)
	})

	// c1 fits nowhere by CPU and memory alone.
	t.Run("nothing is compared after it", func(t *testing.T) {
		u := perDimensionUnit()
		u.Nodes[3] = node("n4", "dc1", 8000, 2000, movable("c1", 2900, 100))
		p := (&fakeSimulation{}).use(testPlanner(nil))
		p.Budget = newBudget(0, 1)
		p.Budget.spend(1)

		_, skips := mustPlan(t, p, u)

		last := skips[len(skips)-1]
		must.Eq(t, "n4", last.NodeID)
		must.Eq(t, Refusal{KindSimulationLimit, reasonPassLimit + laterPass}, Refusal{last.Kind, last.Reason})
	})

	t.Run("the units share the budget of the pass", func(t *testing.T) {
		sim := &fakeSimulation{refuse: func(_, _ string) string { return "memory" }}
		p := sim.use(testPlanner(nil))
		p.Budget = newBudget(0, 104+1) // n4 costs 104, and n5 starts with the last check

		_, skips := mustPlan(t, p, twoCandidates())
		must.Eq(t, KindNoFit, skips[len(skips)-1].Kind)
		must.Len(t, 8, sim.checks)

		plan, skips := mustPlan(t, p, twoCandidates())
		must.Nil(t, plan)
		must.Len(t, 8, sim.checks, must.Sprint("nothing is left"))
		for _, s := range skips[len(skips)-2:] {
			must.Eq(t, Refusal{KindSimulationLimit, reasonPassLimit + laterPass}, Refusal{s.Kind, s.Reason})
			must.False(t, s.Simulated)
		}
	})
}

func TestPlan_LastTriedLast(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name string
		last map[string]bool
		want string
	}{
		{"none", nil, "n4"},
		{"the first", map[string]bool{"n4": true}, "n5"},
		{"all", map[string]bool{"n4": true, "n5": true}, "n4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sim := &fakeSimulation{}
			p := sim.use(testPlanner(nil))
			p.Last = tc.last

			plan, _ := mustPlan(t, p, twoCandidates())

			must.NotNil(t, plan)
			must.Eq(t, tc.want, plan.NodeID)
			must.Len(t, 8, sim.checks, must.Sprint("the other candidate is not tried"))
		})
	}
}

// TestPlan_HoldLast checks that the nodes of Last wait for another pass when
// another candidate was checked, and only then.
func TestPlan_HoldLast(t *testing.T) {
	ci.Parallel(t)

	n4 := Skip{
		NodePool: "default", Datacenter: "dc1", NodeID: "n4", NodeName: "n4-name",
		Kind: KindSimulationLimit, Reason: "not simulated again: the other units have their turn first",
	}
	for _, tc := range []struct {
		name   string
		last   map[string]bool
		checks int
	}{
		{"the other candidate was checked", map[string]bool{"n4": true}, 4},
		{"no other candidate", map[string]bool{"n4": true, "n5": true}, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sim := &fakeSimulation{refuse: func(_, _ string) string { return "memory" }}
			p := sim.use(testPlanner(nil))
			p.Last, p.HoldLast = tc.last, true

			plan, skips := mustPlan(t, p, twoCandidates())

			must.Nil(t, plan)
			must.Len(t, tc.checks, sim.checks)
			if tc.checks == 4 {
				must.Eq(t, n4, skips[len(skips)-1])
			}
		})
	}
}

// TestEvaluate_ScoreLoss checks the limit of what one allocation may lose of its
// score, on perDimensionUnit: a1 and a2 move from n4 to n1.
func TestEvaluate_ScoreLoss(t *testing.T) {
	ci.Parallel(t)

	type parts = map[string]float64
	cases := []struct {
		name    string
		a1, a2  parts // on n4
		target  parts // on n1
		cfg     func(*Config)
		refusal Refusal
		change  float64
		loss    float64
	}{
		{name: "none"},
		{name: "at the limit", a1: parts{"node-affinity": 0.5}, change: -0.5, loss: 0.5},
		{name: "above by rounding", a1: parts{"node-affinity": 0.5 + 5e-10}, change: -0.5, loss: 0.5},
		{
			name: "above the limit",
			a1:   parts{"node-affinity": 0.51},
			refusal: Refusal{KindScoreLoss, "allocation a1 of default/web group web would lose 0.51 of its score on node n1-name, " +
				"more than max_score_loss 0.5: node-affinity 0.51 -> 0.00"},
			change: -0.51, loss: 0.51,
		},
		{
			name: "a gain does not pay for a loss",
			a1:   parts{"job-anti-affinity": -1}, a2: parts{"node-affinity": 0.6},
			refusal: Refusal{KindScoreLoss, "allocation a2 of default/web group web would lose 0.60 of its score on node n1-name, " +
				"more than max_score_loss 0.5: node-affinity 0.60 -> 0.00"},
			change: 0.4, loss: 0.6,
		},
		{
			name: "the largest loss is named",
			a1:   parts{"node-affinity": 0.6}, a2: parts{"node-affinity": 0.9},
			refusal: Refusal{KindScoreLoss, "allocation a2 of default/web group web would lose 0.90 of its score on node n1-name, " +
				"more than max_score_loss 0.5: node-affinity 0.90 -> 0.00"},
			change: -1.5, loss: 0.9,
		},
		{
			name: "the largest loss comes first",
			a1:   parts{"node-affinity": 0.9}, a2: parts{"node-affinity": 0.6},
			refusal: Refusal{KindScoreLoss, "allocation a1 of default/web group web would lose 0.90 of its score on node n1-name, " +
				"more than max_score_loss 0.5: node-affinity 0.90 -> 0.00"},
			change: -1.5, loss: 0.9,
		},
		{
			name:   "the part that lost most is named, and never binpack",
			a1:     parts{"binpack": 1, "node-affinity": 0.9, "allocation-spread": 0.5},
			target: parts{"binpack": 0, "node-affinity": 0.7, "allocation-spread": -0.4},
			refusal: Refusal{KindScoreLoss, "allocation a1 of default/web group web would lose 1.10 of its score on node n1-name, " +
				"more than max_score_loss 0.5: allocation-spread 0.50 -> -0.40"},
			change: -1.1, loss: 1.1,
		},
		{
			name: "a part only the target has",
			a1:   parts{"binpack": 1}, target: parts{"binpack": 1, "job-anti-affinity": -1},
			refusal: Refusal{KindScoreLoss, "allocation a1 of default/web group web would lose 1.00 of its score on node n1-name, " +
				"more than max_score_loss 0.5: job-anti-affinity 0.00 -> -1.00"},
			change: -1, loss: 1,
		},
		{name: "how full the nodes are does not count", a1: parts{"binpack": 1}, target: parts{"binpack": 0}},
		{name: "not scored", target: parts{"node-affinity": -1}},
		{
			name: "a limit of 0", a1: parts{"node-affinity": 0.01}, cfg: func(c *Config) { c.MaxScoreLoss = 0 },
			refusal: Refusal{KindScoreLoss, "allocation a1 of default/web group web would lose 0.01 of its score on node n1-name, " +
				"more than max_score_loss 0: node-affinity 0.01 -> 0.00"},
			change: -0.01, loss: 0.01,
		},
		{
			name: "just above the limit", a1: parts{"node-affinity": 0.3025}, cfg: func(c *Config) { c.MaxScoreLoss = 0.3 },
			refusal: Refusal{KindScoreLoss, "allocation a1 of default/web group web would lose 0.302 of its score on node n1-name, " +
				"more than max_score_loss 0.3: node-affinity 0.302 -> 0.000"},
			change: -0.3025, loss: 0.3025,
		},
		{
			name: "a limit with more decimals", a1: parts{"node-affinity": 0.13}, cfg: func(c *Config) { c.MaxScoreLoss = 0.125 },
			refusal: Refusal{KindScoreLoss, "allocation a1 of default/web group web would lose 0.13 of its score on node n1-name, " +
				"more than max_score_loss 0.125: node-affinity 0.13 -> 0.00"},
			change: -0.13, loss: 0.13,
		},
		{
			name: "as little above the limit as is refused", a1: parts{"node-affinity": 0.5 + 2e-9},
			refusal: Refusal{KindScoreLoss, "allocation a1 of default/web group web would lose 0.500000002 of its score on node n1-name, " +
				"more than max_score_loss 0.5: node-affinity 0.500000002 -> 0.000000000"},
			change: -0.5, loss: 0.5,
		},
		{
			name: "after low_improvement", a1: parts{"node-affinity": 1}, cfg: func(c *Config) { c.MinImprovement = 0.9 },
			refusal: Refusal{KindLowImprovement, "expected improvement 0.350 below min_improvement 0.900"},
			change:  -1, loss: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sim := &fakeSimulation{current: map[string]parts{}, parts: map[string]parts{"n1": tc.target}}
			for id, p := range map[string]parts{"a1": tc.a1, "a2": tc.a2} {
				if p != nil {
					sim.current[id] = p
				}
			}
			p := sim.use(testPlanner(tc.cfg))
			u := perDimensionUnit()

			plan, refusal := mustEvaluate(t, p, u, u.Nodes[3])

			must.Eq(t, tc.refusal, refusal)
			must.NotNil(t, plan, must.Sprint("the plan comes with the refusal"))
			must.InDelta(t, tc.change, plan.ScoreChange, 1e-8)
			must.InDelta(t, tc.loss, plan.MaxScoreLoss, 1e-8)

			simulated, refusal := mustSimulate(t, p, u, u.Nodes[3])
			must.Eq(t, Refusal{}, refusal, must.Sprint("Simulate never refuses on the scores"))
			must.Eq(t, plan, simulated)
		})
	}

	t.Run("after would_grow", func(t *testing.T) {
		sim := &fakeSimulation{current: map[string]parts{"m4": {"node-affinity": 1}}}
		u := growsUnit()

		plan, refusal := mustEvaluate(t, sim.use(testPlanner(nil)), u, u.Nodes[3])

		must.Eq(t, KindWouldGrow, refusal.Kind)
		must.Eq(t, 1.0, plan.MaxScoreLoss)
	})
}

func TestSimulate_MoveScores(t *testing.T) {
	ci.Parallel(t)

	sim := &fakeSimulation{
		current: map[string]map[string]float64{"a1": {"binpack": 0.3, "node-affinity": 1}},
		parts:   map[string]map[string]float64{"n1": {"binpack": 0.8, "job-anti-affinity": -0.25}},
	}
	u := perDimensionUnit()

	plan, _ := mustSimulate(t, sim.use(testPlanner(nil)), u, u.Nodes[3])

	must.Eq(t, []Move{
		{AllocID: "a1", TargetNodeID: "n1", Scored: true, ScoreBefore: 1, ScoreAfter: -0.25},
		{AllocID: "a2", TargetNodeID: "n1"},
	}, plan.Moves)

	t.Run("a failed read", func(t *testing.T) {
		boom := errors.New("boom")
		sim := &fakeSimulation{currentErr: boom}

		plan, refusal, err := sim.use(testPlanner(nil)).Simulate(context.Background(), u, u.Nodes[3])

		must.ErrorIs(t, err, boom)
		must.StrContains(t, err.Error(), "allocation a1")
		must.Nil(t, plan)
		must.Eq(t, Refusal{}, refusal)
	})
}

// TestPlan_ScoreLossTriesTheNext checks that a loss of score is a refusal of the
// scheduler checks like the others: the next candidate has its turn.
func TestPlan_ScoreLossTriesTheNext(t *testing.T) {
	ci.Parallel(t)

	sim := &fakeSimulation{current: map[string]map[string]float64{"a1": {"node-affinity": 1}}}

	plan, skips := mustPlan(t, sim.use(testPlanner(nil)), twoCandidates())

	must.NotNil(t, plan)
	must.Eq(t, "n5", plan.NodeID)
	last := skips[len(skips)-1]
	must.Eq(t, "n4", last.NodeID)
	must.Eq(t, KindScoreLoss, last.Kind)
	must.True(t, last.Simulated)
}

// BenchmarkPlan_NoGain measures Plan on 5000 nodes at 25 % beside an empty one:
// no drain makes a larger free block, which is the usual state of a large pool
// after its rebalance, so every pass pays for it.
func BenchmarkPlan_NoGain(b *testing.B) {
	nodes := []*Node{node("empty", "dc1", 4000, 8000)}
	for i := range 5000 {
		var allocs []*Alloc
		for j := range 10 {
			allocs = append(allocs, movable(fmt.Sprintf("a%d-%d", i, j), 100, 200))
		}
		nodes = append(nodes, node(fmt.Sprintf("n%04d", i), "dc1", 4000, 8000, allocs...))
	}
	u := dcUnit(nodes...)
	p := (&fakeSimulation{}).use(testPlanner(nil))

	var plan *Plan
	var skips []Skip
	var err error
	for b.Loop() {
		plan, skips, err = p.Plan(context.Background(), u)
		must.NoError(b, err)
	}

	must.Nil(b, plan)
	must.Len(b, len(nodes), skips)
	must.Eq(b, KindLowImprovement, skips[len(skips)-1].Kind)
}
