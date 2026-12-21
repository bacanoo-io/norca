// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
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

// growsUnit is the unit where the move frees memory but spreads CPU.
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

func TestPlan_BelowThreshold(t *testing.T) {
	ci.Parallel(t)

	u := dcUnit(
		node("n1", "dc1", 1000, 1000, movable("a1", 400, 400)),
		node("n2", "dc1", 1000, 1000, movable("a2", 600, 600)),
	)
	plan, skips := testPlanner(nil).Plan(u)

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
		plan, skips := testPlanner(nil).Plan(u)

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
		plan, skips := testPlanner(nil).Plan(u)

		must.NotNil(t, plan)
		must.Eq(t, "n1", plan.NodeID)
		must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: "n2"}}, plan.Moves)
		must.Eq(t, full(), skips)
	})
}

func TestPlan_ImprovementPerDimension(t *testing.T) {
	ci.Parallel(t)

	p := testPlanner(func(c *Config) { c.MinImprovement = 0.1 })
	plan, _ := p.Plan(perDimensionUnit())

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

	// The memory dimension carries the plan; F alone drops too little.
	must.InDelta(t, 0.135, plan.Improvement, 0.001)
	must.InDelta(t, 0.135, Improvement(plan.Before, plan.After), 0.001)
	must.InDelta(t, 0.028, plan.Before.Max()-plan.After.Max(), 0.001)
	must.Less(t, p.Config.MinImprovement, plan.Before.Max()-plan.After.Max())
}

func TestPlan_ImprovementGrows(t *testing.T) {
	ci.Parallel(t)

	t.Run("eligible", func(t *testing.T) {
		p := testPlanner(nil)
		u := growsUnit()

		plan, skips := p.Plan(u)
		must.Nil(t, plan)
		must.SliceContains(t, skips, Skip{NodePool: "default", Datacenter: "dc1", NodeID: "n4", NodeName: "n4-name", Kind: KindWouldGrow, Reason: "fragmentation would grow"})

		refused, refusal := p.Evaluate(u, u.Nodes[3])
		must.Eq(t, Refusal{KindWouldGrow, "fragmentation would grow"}, refusal)
		must.NotNil(t, refused)
		mustFrag(t, Frag{CPU: 0.627, Memory: 0.676}, refused.Before)
		mustFrag(t, Frag{CPU: 0.647, Memory: 0.459}, refused.After)
		must.Eq(t, []Move{{AllocID: "m4", TargetNodeID: "n1"}}, refused.Moves)
	})

	t.Run("ineligible", func(t *testing.T) {
		p := testPlanner(func(c *Config) { c.AfterDrain = AfterDrainIneligible })

		plan, _ := p.Plan(growsUnit())
		must.NotNil(t, plan)
		must.Eq(t, "n4", plan.NodeID)
		mustFrag(t, Frag{CPU: 0.627, Memory: 0.676}, plan.Before)
		mustFrag(t, Frag{CPU: 0.526, Memory: 0.588}, plan.After)
		must.Eq(t, []Move{{AllocID: "m4", TargetNodeID: "n1"}}, plan.Moves)
	})
}

func TestPlan_RespectsMaxTargetUtilization(t *testing.T) {
	ci.Parallel(t)

	u := dcUnit(
		node("n1", "dc1", 2000, 2000, movable("a1", 200, 200)),
		node("n2", "dc1", 2000, 2000, staying("s2", 1600, 1600)),
	)

	// The move would fill n2 to 0.9, above the default 0.85.
	plan, skips := testPlanner(func(c *Config) { c.FragmentationThreshold = 0.1 }).Plan(u)
	must.Nil(t, plan)
	must.Eq(t, []Skip{
		{NodePool: "default", Datacenter: "dc1", NodeID: "n2", NodeName: "n2-name", Kind: KindUtilization, Reason: "utilization 0.80 above max_candidate_utilization 0.40"},
		{NodePool: "default", Datacenter: "dc1", NodeID: "n1", NodeName: "n1-name", Kind: KindNoFit, Reason: "allocation a1 fits no other node"},
	}, skips)

	// At 0.9 the same move fits.
	p := testPlanner(func(c *Config) {
		c.MaxTargetUtilization = 0.9
		c.MinImprovement = 0.05
	})
	plan, refusal := p.Evaluate(u, u.Nodes[0])
	must.Eq(t, Refusal{}, refusal)
	must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: "n2"}}, plan.Moves)
}

// TestEvaluate_RefusesANodeOutsideTheUnit checks that Evaluate refuses a
// candidate that is not a node of the unit: the simulation would count the
// work of another unit on its targets.
func TestEvaluate_RefusesANodeOutsideTheUnit(t *testing.T) {
	ci.Parallel(t)

	u := dcUnit(
		node("n1", "dc1", 2000, 2000, movable("a1", 200, 200)),
		node("n2", "dc1", 2000, 2000, movable("a2", 1000, 1000)),
	)
	p := testPlanner(func(c *Config) { c.MinImprovement = 0.05 })

	plan, refusal := p.Evaluate(u, u.Nodes[0])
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
		plan, refusal := p.Evaluate(u, candidate)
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

		// Kept in the unit, the emptied n4 frees what n1 gives up.
		plan, skips := testPlanner(nil).Plan(u())
		must.Nil(t, plan)
		must.SliceContains(t, skips, Skip{NodePool: "default", Datacenter: "dc1", NodeID: "n4", NodeName: "n4-name", Kind: KindLowImprovement,
			Reason: "expected improvement 0.000 below min_improvement 0.100"})

		plan, _ = testPlanner(func(c *Config) { c.AfterDrain = AfterDrainIneligible }).Plan(u())
		must.NotNil(t, plan)
		must.Eq(t, "n4", plan.NodeID)
		mustFrag(t, Frag{CPU: 0.744, Memory: 0.744}, plan.Before)
		mustFrag(t, Frag{CPU: 0.655, Memory: 0.655}, plan.After)
		must.Eq(t, []Move{{AllocID: "a4", TargetNodeID: "n1"}}, plan.Moves)
	})

	t.Run("a growing dimension is refused", func(t *testing.T) {
		u := dcUnit(
			node("n1", "dc1", 2000, 2000, staying("s1", 1000, 1000)),
			node("n2", "dc1", 2000, 2000, staying("s2", 1000, 1000)),
			node("n3", "dc1", 2000, 2000, staying("s3", 1000, 1000)),
			node("n4", "dc1", 2000, 4000, movable("a4", 100, 100)),
		)
		p := testPlanner(func(c *Config) { c.AfterDrain = AfterDrainIneligible })

		plan, skips := p.Plan(u)
		must.Nil(t, plan)
		must.SliceContains(t, skips, Skip{NodePool: "default", Datacenter: "dc1", NodeID: "n4", NodeName: "n4-name", Kind: KindWouldGrow, Reason: "fragmentation would grow"})

		refused, refusal := p.Evaluate(u, u.Nodes[3])
		must.Eq(t, Refusal{KindWouldGrow, "fragmentation would grow"}, refusal)
		mustFrag(t, Frag{CPU: 0.612, Memory: 0.435}, refused.Before)
		mustFrag(t, Frag{CPU: 0.655, Memory: 0.655}, refused.After)
	})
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

	plan, skips := p.Plan(u)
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
		node("n2", "dc1", 2000, 2000),
		node("n3", "dc2", 2000, 2000, staying("s3", 800, 800)),
		node("n4", "dc2", 2000, 2000, staying("s4", 800, 800)),
	}}
	p := testPlanner(func(c *Config) {
		c.Scope = ScopeRegion
		c.MinImprovement = 0
	})

	plan, _ := p.Plan(u)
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

	plan, _ := testPlanner(nil).Plan(perDimensionUnit())
	must.NotNil(t, plan)
	must.Eq(t, map[string]string{"a1": "dc1", "a2": "dc1"}, plan.Hints)
}

// refuseNode refuses one node and asks next for the others.
type refuseNode struct {
	id   string
	next Fitter
}

func (r refuseNode) Fits(a *Alloc, target *Node) bool {
	return target.ID != r.id && r.next.Fits(a, target)
}

func TestPlan_FitterIsReplaceable(t *testing.T) {
	ci.Parallel(t)

	// n2 is the tightest fit, so the default fit takes it.
	u := dcUnit(
		node("n1", "dc1", 2000, 2000, staying("s1", 200, 700)),
		node("n2", "dc1", 2000, 2000, staying("s2", 200, 800)),
		node("n3", "dc1", 2000, 2000, staying("s3", 200, 700)),
		node("n4", "dc1", 2000, 2000, movable("a1", 100, 350), movable("a2", 100, 350)),
	)

	p := testPlanner(nil)
	plan, _ := p.Plan(u)
	must.NotNil(t, plan)
	must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: "n2"}, {AllocID: "a2", TargetNodeID: "n2"}}, plan.Moves)

	p.Fit = refuseNode{id: "n2", next: ResourceFit{MaxTargetUtilization: p.Config.MaxTargetUtilization}}
	plan, _ = p.Plan(u)
	must.NotNil(t, plan)
	must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: "n1"}, {AllocID: "a2", TargetNodeID: "n1"}}, plan.Moves)
}

func TestPlan_NotCandidateStillTarget(t *testing.T) {
	ci.Parallel(t)

	u := perDimensionUnit()
	u.Nodes[0].NotCandidate, u.Nodes[0].NotCandidateKind = "protected", KindProtected

	plan, skips := testPlanner(nil).Plan(u)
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
	want, wantSkips := p.Plan(u)
	must.NotNil(t, want)
	must.Eq(t, "n4", want.NodeID)
	must.Eq(t, []Move{{AllocID: "a1", TargetNodeID: "n1"}, {AllocID: "a2", TargetNodeID: "n1"}}, want.Moves)

	for range 20 {
		shuffle()
		got, gotSkips := p.Plan(u)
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
			nodeID: "n4", kind: KindWouldGrow, reason: "fragmentation would grow",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, skips := testPlanner(tc.cfg).Plan(tc.unit())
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
// that Evaluate refuses with would_grow, without a refusal and with the same
// numbers: the acceptance belongs to Evaluate alone.
func TestSimulate_NoAcceptance(t *testing.T) {
	ci.Parallel(t)

	p := testPlanner(nil)
	u := growsUnit()

	refused, refusal := p.Evaluate(u, u.Nodes[3])
	must.Eq(t, KindWouldGrow, refusal.Kind)
	must.True(t, refusal.Refused())

	plan, refusal := p.Simulate(u, u.Nodes[3])
	must.False(t, refusal.Refused())
	must.NotNil(t, plan)
	must.Eq(t, refused.Before, plan.Before)
	must.Eq(t, refused.After, plan.After)
	must.Eq(t, refused.Moves, plan.Moves)

	t.Run("its own refusals", func(t *testing.T) {
		other := node("x1", "dc2", 2000, 2000, movable("ax", 200, 200))
		_, refusal := p.Simulate(u, other)
		must.Eq(t, KindNotInUnit, refusal.Kind)

		idle := dcUnit(
			node("n1", "dc1", 2000, 2000, movable("a1", 200, 200)),
			node("n2", "dc1", 2000, 2000, staying("s2", 100, 100)),
		)
		_, refusal = p.Simulate(idle, idle.Nodes[1])
		must.Eq(t, KindNoAllocation, refusal.Kind)

		full := dcUnit(
			node("n1", "dc1", 2000, 2000, movable("a1", 200, 200)),
			node("n2", "dc1", 2000, 2000, staying("s2", 1600, 1600)),
		)
		_, refusal = p.Simulate(full, full.Nodes[0])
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

	plan, skips := testPlanner(nil).Plan(u)

	must.Nil(t, plan)
	must.Len(t, len(u.Nodes), skips)
	for _, s := range skips {
		must.Eq(t, KindProtected, s.Kind)
		must.Eq(t, "not a candidate: held by hand", s.Reason)
	}
}
