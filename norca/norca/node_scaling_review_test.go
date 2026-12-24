// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
)

// These tests set the random sources of the process (simtest.NewRunner), so none of
// them is parallel.

// fleetNode is a node with 4 cores of 1000 MHz and 4000 MB.
func fleetNode(dc string) simtest.NodeSpec {
	return simtest.NodeSpec{DC: dc, Pool: "default", CPU: 4000, Cores: 4, MemoryMB: 4000, DiskMB: 20000}
}

// fleetJob is a service of one group with one task.
func fleetJob(name string, count, cpu, memory int, change func(*simtest.JobSpec)) simtest.JobSpec {
	j := simtest.JobSpec{Name: name, Groups: []simtest.GroupSpec{{
		Name: "g", Count: count, Tasks: []simtest.TaskSpec{{Name: "main", CPU: cpu, MemoryMB: memory}},
	}}}
	if change != nil {
		change(&j)
	}
	return j
}

func gpus(n int) []simtest.DeviceSpec {
	return []simtest.DeviceSpec{{Vendor: "nvidia", Type: "gpu", Name: "t4", Count: n}}
}

// TestFleet_PackedIsPlaced checks the central promise by hand: 7 allocations of 1500
// MHz, of which 2 fit a node of 4000 MHz. One node is there, so 5 have no place, and
// they need 3 nodes: a scale of 4, no node empty, nothing left waiting.
func TestFleet_PackedIsPlaced(t *testing.T) {
	f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 1, min: 1, max: 10}},
		[]simtest.JobSpec{fleetJob("web", 7, 1500, 500, nil)}, 20)
	must.SliceEmpty(t, f.waiting)
	must.SliceEmpty(t, f.unhelped)
	must.SliceEmpty(t, f.empty)
	must.Eq(t, 4, f.scale("a"))
	raises, lowers := f.moves("a")
	must.Eq(t, 0, lowers)
	must.LessEq(t, 1, raises)
}

// simpleWork is a Shape for what the packing knows: CPU, memory, disk, lifecycle tasks,
// distinct_hosts, dynamic ports, and constraints and spreads on the datacenter.
func simpleWork(g *simtest.Gen, j *simtest.JobSpec) {
	if j.Type != "batch" {
		j.Type = "service"
	}
	j.Pool, j.Priority, j.Constraints, j.App = "", 50, nil, ""
	for i := range j.Groups {
		tg := &j.Groups[i]
		tg.Separate, tg.Colocate, tg.StaticPorts = nil, nil, nil
		tg.Constraints = slices.DeleteFunc(tg.Constraints, func(c simtest.ConstraintSpec) bool { return c.Op != "distinct_hosts" })
		for k := range tg.Tasks {
			tg.Tasks[k].Devices = nil
		}
	}
}

// openWork is a Shape that leaves in what the findings are about.
func openWork(g *simtest.Gen, j *simtest.JobSpec) {
	if j.Type != "batch" {
		j.Type = "service"
	}
	j.Pool = ""
}

type fleetRandom struct {
	shape func(*simtest.Gen, *simtest.JobSpec)
	// alike says that the nodes of all groups differ only in the datacenter and size.
	alike bool
	// single says that there is one job with one group.
	single bool
}

// randomFleet makes the groups and jobs of a seed.
func randomFleet(seed uint64, r fleetRandom) ([]*fleetGroup, []simtest.JobSpec) {
	g := simtest.NewGen(seed, simtest.Config{Shape: r.shape})
	var groups []*fleetGroup
	for i := range g.Between(1, 3) {
		n := g.Node("")
		n.Pool = "default"
		n.DC = fmt.Sprintf("dc%d", i+1)
		n.CPU, n.Cores = max(n.CPU, 2000), max(n.Cores, 2)
		n.MinDynamicPort, n.MaxDynamicPort, n.ReservedPorts = 0, 0, ""
		n.Class = fmt.Sprintf("class%d", i+1)
		if r.alike {
			n.Attr, n.Meta, n.Devices = nil, nil, nil
		}
		// One node at least: the MHz of a core is read from a node of the group.
		groups = append(groups, &fleetGroup{name: fmt.Sprintf("group%d", i+1), node: n, start: g.Between(1, 2), max: 40, join: g.Between(1, 5)})
	}
	jobs := g.Between(1, 4)
	if r.single {
		jobs = 1
	}
	var out []simtest.JobSpec
	for i := range jobs {
		j := g.Job(fmt.Sprintf("job%d", i))
		for k := range j.DCs {
			j.DCs[k] = fmt.Sprintf("dc%d", 1+g.IntN(len(groups)))
		}
		if r.single {
			j.Groups = j.Groups[:1]
		}
		for k := range j.Groups {
			j.Groups[k].Count *= 2
		}
		out = append(out, j)
	}
	return groups, out
}

// fleetSeeds are the seeds of a random test: NORCA_SCHED_SEED=n runs the seed n alone,
// NORCA_SCHED_FLEET=n runs n of them.
func fleetSeeds(t *testing.T, n uint64) (first, last uint64) {
	t.Helper()
	if text := os.Getenv(simSeedEnv); text != "" {
		seed, err := strconv.ParseUint(text, 10, 64)
		must.NoError(t, err)
		return seed, seed + 1
	}
	if text := os.Getenv("NORCA_SCHED_FLEET"); text != "" {
		more, err := strconv.ParseUint(text, 10, 64)
		must.NoError(t, err)
		return 0, more
	}
	return 0, n
}

// runRandomFleets runs the fleets of the seeds and returns in how many of them work
// waits that a new node would take, without the work that is unverifiable.
func runRandomFleets(t *testing.T, r fleetRandom) (runs, waits int) {
	t.Helper()
	added, idle, sized := 0, 0, 0
	first, last := fleetSeeds(t, 60)
	for seed := first; seed < last; seed++ {
		groups, jobs := randomFleet(seed, r)
		f := runFleet(t, seed, nil, groups, jobs, 60)
		runs++
		sized += f.sized
		for _, g := range groups {
			more := f.scale(g.name) - g.start
			added += more
			if more > 0 {
				idle += len(slices.DeleteFunc(slices.Clone(f.empty), func(name string) bool { return !strings.HasPrefix(name, g.name+"-") }))
			}
		}
		if len(f.givenUp()) > 0 {
			waits++
			t.Logf("seed %d: waiting %q, empty %v, scales %s, reasons %q", seed, f.waiting, f.empty, f.scales(), f.reasons)
		}
	}
	t.Logf("seeds %d to %d: %d nodes added, %d empty in the groups that grew, %d allocations compared, work waits in %d", first, last-1, added, idle, sized, waits)
	return runs, waits
}

// TestFleet_RandomSingle is the comparison of the packing with the scheduler for one
// kind of work, where both can split it one way only: what a new node of a group
// would take has a place in the end.
func TestFleet_RandomSingle(t *testing.T) {
	_, waits := runRandomFleets(t, fleetRandom{shape: simpleWork, alike: true, single: true})
	must.Eq(t, 0, waits)
}

// TestFleet_RandomMixed has up to 4 jobs with up to 3 groups, of what the packing knows.
// The scheduler puts them on the new nodes another way than they were packed.
func TestFleet_RandomMixed(t *testing.T) {
	runs, waits := runRandomFleets(t, fleetRandom{shape: simpleWork, alike: true})
	must.Eq(t, 0, waits, must.Sprintf("in %d of %d runs work waits for ever", waits, runs))
}

// TestFleet_RandomOpen is the same with everything the generator makes: constraints on
// attributes, devices, static ports, rules between allocations.
func TestFleet_RandomOpen(t *testing.T) {
	runs, waits := runRandomFleets(t, fleetRandom{shape: openWork})
	must.Eq(t, 0, waits, must.Sprintf("in %d of %d runs work waits for ever", waits, runs))
}

// TestFleet_BalanceFollowsTheExpander: the preferred group is full at its maximum of 6
// nodes. Three times a burst of an hour needs 3 nodes, which the other group gets. When it
// is over they go again: with an order of the groups, no node of the first one goes in
// their place.
func TestFleet_BalanceFollowsTheExpander(t *testing.T) {
	for _, expander := range []string{autoscaler.ExpanderPriority, autoscaler.ExpanderFill} {
		t.Run(expander, func(t *testing.T) {
			group := func(name, dc string, priority float64) *fleetGroup {
				spec := scaleDownSpec()
				spec["priority"] = priority
				return &fleetGroup{name: name, node: fleetNode(dc), max: 6, spec: spec}
			}
			a, b := group("a", "dc1", 1), group("b", "dc2", 2)
			a.start = 6
			burst := fleetJob("burst", 3, 3000, 500, nil)
			var after []simtest.Event
			for range 3 {
				after = append(append(after, simtest.Event{Kind: simtest.JobRegister, Job: &burst}), fleetTicks(120)...)
				after = append(append(after, simtest.Event{Kind: simtest.JobStop, Name: "burst", Job: &simtest.JobSpec{Name: "burst"}}), fleetTicks(480)...)
			}
			scaling := &autoscaler.NodeScalingConfig{Expander: expander, Pools: map[string]*autoscaler.NodePoolScaling{"default": {Balance: pointer.Of(true)}}}
			f := runFleet(t, 1, scaling, []*fleetGroup{a, b}, []simtest.JobSpec{fleetJob("web", 6, 3000, 500, nil)}, 10, after...)
			raised, lowered := f.moves("a")
			t.Logf("a was raised %d and lowered %d times, scales %s", raised, lowered, f.scales())
			must.Eq(t, 0, raised)
			must.Eq(t, 0, lowered)
			must.SliceEmpty(t, f.waiting)
		})
	}
}

// TestFleet_BalanceOfBoundWork: the work of a is bound to its datacenter and fills its 6
// nodes, and b has 3 empty ones. a is far above its share, but its work cannot move: the
// nodes of b go but one, and a never gives one that would be bought again.
func TestFleet_BalanceOfBoundWork(t *testing.T) {
	for _, isOld := range []bool{false, true} {
		t.Run(fmt.Sprintf("an operator that does not know the list %t", isOld), func(t *testing.T) {
			f := runFleet(t, 1, nil, []*fleetGroup{
				{name: "a", node: fleetNode("dc1"), start: 6, max: 10, spec: scaleDownSpec(), oldOperator: isOld},
				{name: "b", node: fleetNode("dc2"), start: 3, max: 10, spec: scaleDownSpec(), oldOperator: isOld},
			}, []simtest.JobSpec{fleetJob("web", 6, 3000, 500, func(j *simtest.JobSpec) { j.DCs = []string{"dc1"} })}, 960)
			t.Logf("scales %s", f.scales())
			raised, lowered := f.moves("a")
			must.Eq(t, 0, raised+lowered)
			must.Eq(t, 1, f.scale("b"))
		})
	}
}

// TestFleet_BalanceTakesTheHeadroom: the 6 allocations of a fill a node each, and its
// headroom of 2 nodes makes 8. The other group is empty and gives its nodes one after
// the other. No node of a may go for the balance of the pool: its headroom would be
// short by one, and a node would be bought again.
func TestFleet_BalanceTakesTheHeadroom(t *testing.T) {
	down := map[string]any{"scale_down": map[string]any{}}
	f := runFleet(t, 1, nil, []*fleetGroup{
		{name: "a", node: fleetNode("dc1"), start: 8, min: 1, max: 20, spec: map[string]any{"policy": down, "headroom_nodes": 2.0}},
		{name: "b", node: fleetNode("dc2"), start: 6, min: 1, max: 20, spec: map[string]any{"policy": down}},
	}, []simtest.JobSpec{fleetJob("web", 6, 4000, 500, func(j *simtest.JobSpec) { j.DCs = []string{"dc1"} })}, 480)
	raises, lowers := f.moves("a")
	t.Logf("scales %v", f.scales())
	must.Eq(t, 0, raises)
	must.Eq(t, 0, lowers)
}

// TestFleet_RandomAddAndRemove lets random work of one kind stand for four hours in
// groups with a scale down and a random headroom, with and without the balance of the
// pool and the reserve for the loss of a datacenter. A scale may go up after it went down,
// when the work of a node of another group moved in and took of the headroom: by no more
// nodes than the other groups gave up until then, and nothing changes any more in the last
// quarter of the time. With the reserve it may also get a node back that it gave up itself:
// its work took of the headroom of another group, which got a node for that, and a larger
// group wants a larger reserve. That is once for each node that the other one got.
func TestFleet_RandomAddAndRemove(t *testing.T) {
	for _, balance := range []bool{false, true} {
		for _, reserve := range []bool{false, true} {
			t.Run(fmt.Sprintf("balance %t reserve %t", balance, reserve), func(t *testing.T) {
				addAndRemove(t, reserve, &autoscaler.NodeScalingConfig{Pools: map[string]*autoscaler.NodePoolScaling{
					"default": {Balance: pointer.Of(balance), ReserveDatacenterLoss: reserve},
				}})
			})
		}
	}
}

// TestFleet_ReserveStandsStill: eight allocations stand in three datacenters, and each
// group keeps the reserve for the loss of another one. The pool gets to its size once. A
// node that went or joined must not make the use of its group look larger for a moment:
// another group was raised for it by a node, that one went again, and so on.
func TestFleet_ReserveStandsStill(t *testing.T) {
	var groups []*fleetGroup
	for i, memory := range []int{1024, 512, 2048} {
		groups = append(groups, &fleetGroup{
			name: fmt.Sprintf("group%d", i+1), start: 6, min: 1, max: 40, join: []int{3, 5, 4}[i],
			node: simtest.NodeSpec{DC: fmt.Sprintf("dc%d", i+1), Pool: "default", CPU: 2000, Cores: 2, MemoryMB: memory, DiskMB: 1000},
			spec: map[string]any{
				"policy":         map[string]any{"scale_down": map[string]any{}},
				"headroom_nodes": []float64{2, 0, 1}[i],
			},
		})
	}
	scaling := &autoscaler.NodeScalingConfig{Pools: map[string]*autoscaler.NodePoolScaling{
		"default": {Balance: pointer.Of(true), ReserveDatacenterLoss: true},
	}}
	job := fleetJob("web", 8, 500, 512, func(j *simtest.JobSpec) {
		j.Affinities = []simtest.AffinitySpec{{L: "${node.datacenter}", Op: "=", R: "dc1", Weight: -50}}
		j.Spreads = []simtest.SpreadSpec{{Attribute: "${meta.rack}", Weight: 30}}
		j.Groups[0].Spreads = []simtest.SpreadSpec{{Attribute: "${node.datacenter}", Weight: 30}}
	})
	f := runFleet(t, 74, scaling, groups, []simtest.JobSpec{job}, 480)
	t.Logf("scales %s", f.scales())
	for _, g := range groups {
		h := f.history[g.name]
		must.Eq(t, h[len(h)/2], h[len(h)-1], must.Sprint(g.name))
		must.SliceEmpty(t, slices.DeleteFunc(slices.Clone(h[len(h)/2:]), func(n int64) bool { return n == h[len(h)-1] }),
			must.Sprintf("%s goes on: %s\n%s", g.name, f.scales(), strings.Join(f.decisions, "\n")))
	}
}

// TestFleet_SystemWorkWithoutNode: the work is too large beside an agent on each node, but
// nothing says that of an empty group. The first node tells it, and no other one is
// tried.
func TestFleet_SystemWorkWithoutNode(t *testing.T) {
	agent := fleetJob("agent", 1, 1200, 100, func(j *simtest.JobSpec) { j.Type = structs.JobTypeSystem })
	groups := []*fleetGroup{{name: "a", node: fleetNode("dc1"), max: 30, spec: scaleDownSpec()}}
	f := runFleet(t, 1, nil, groups, []simtest.JobSpec{agent, fleetJob("web", 4, 3000, 500, nil)}, 480)
	t.Logf("scales %s, reasons %q", f.scales(), f.reasons)
	must.Eq(t, 1, f.made)
}

func addAndRemove(t *testing.T, reserve bool, scaling *autoscaler.NodeScalingConfig) {
	t.Helper()
	first, last := fleetSeeds(t, 15)
	lowered := 0
	for seed := first; seed < last; seed++ {
		groups, jobs := randomFleet(seed, fleetRandom{shape: simpleWork, alike: true, single: true})
		for i, g := range groups {
			g.start, g.min = 6, 1
			g.spec = map[string]any{
				"policy":         map[string]any{"scale_down": map[string]any{}},
				"headroom_nodes": float64((int(seed) + i) % 3),
			}
		}
		f := runFleet(t, seed, scaling, groups, jobs, 480)
		for _, g := range groups {
			h, wentDown := f.history[g.name], false
			var again, left, gave, grown int64
			for i := 1; i < len(h); i++ {
				for _, other := range groups {
					if o := f.history[other.name]; other != g {
						left += max(o[i-1]-o[i], 0)
						if reserve && wentDown {
							grown += max(o[i]-o[i-1], 0)
						}
					}
				}
				if h[i] < h[i-1] {
					wentDown = true
					gave += h[i-1] - h[i]
					lowered++
				}
				if h[i] > h[i-1] && wentDown {
					again += h[i] - h[i-1]
				}
				if again > left+min(grown, gave) {
					t.Errorf("seed %d: %s got %d nodes back at tick %d, the others gave up %d and got %d: %s\n%s",
						seed, g.name, again, i+1, left, grown, f.scales(), strings.Join(f.decisions, "\n"))
					break
				}
			}
			if late := h[len(h)*3/4:]; slices.Min(late) != slices.Max(late) {
				t.Errorf("seed %d: %s still changes: %s", seed, g.name, f.scales())
			}
		}
		must.SliceEmpty(t, f.waiting, must.Sprintf("seed %d", seed))
	}
	t.Logf("%d nodes removed", lowered)
	if last-first > 1 {
		must.Positive(t, lowered)
	}
}

// TestFleet_Stuck: work that a node of the group would take must not be given up.
func TestFleet_Stuck(t *testing.T) {
	arch := func(value string) simtest.NodeSpec {
		n := fleetNode("dc1")
		n.Attr = map[string]string{"cpu.arch": value}
		return n
	}
	gpu := fleetNode("dc1")
	gpu.Devices = gpus(1)

	cases := []struct {
		name    string
		scaling *autoscaler.NodeScalingConfig
		groups  []*fleetGroup
		jobs    []simtest.JobSpec
		after   []simtest.Event
		want    map[string]int
	}{{
		// The group of the other architecture has no node, so nothing says that it is
		// the wrong one, and it has the fewest. It gets its minimum only. The second group
		// is the right one: 2 nodes for 2 allocations.
		name: "the wrong group first",
		groups: []*fleetGroup{
			{name: "amd", node: arch("amd64"), start: 1, max: 10},
			{name: "arm", node: arch("arm64"), start: 0, max: 10},
		},
		jobs: []simtest.JobSpec{fleetJob("web", 2, 3000, 500, func(j *simtest.JobSpec) {
			j.Constraints = []simtest.ConstraintSpec{{L: "${attr.cpu.arch}", Op: "=", R: "amd64"}}
		})},
		want: map[string]int{"amd": 2},
	}, {
		// A node has 1 GPU, 4 allocations want one each: 4 nodes.
		name:   "devices",
		groups: []*fleetGroup{{name: "gpu", node: gpu, start: 1, max: 10}},
		jobs: []simtest.JobSpec{fleetJob("train", 4, 500, 500, func(j *simtest.JobSpec) {
			j.Groups[0].Tasks[0].Devices = []simtest.RequestSpec{{Name: "nvidia/gpu", Count: 1}}
		})},
		want: map[string]int{"gpu": 4},
	}, {
		// The system job takes 500 of the 4000 MHz of each node: 1 allocation of 2000
		// MHz fits beside it, not 2. 5 allocations need 5 nodes.
		name:   "a system job on each node",
		groups: []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 1, max: 10}},
		jobs: []simtest.JobSpec{
			fleetJob("logs", 1, 500, 100, func(j *simtest.JobSpec) { j.Type = "system" }),
			fleetJob("web", 5, 2000, 500, nil),
		},
		want: map[string]int{"a": 5},
	}, {
		// The group is at its maximum of 2 when its node joins. A person raises the
		// maximum half an hour later: 4 allocations, one for each node, need 4 nodes.
		name:   "the maximum is raised later",
		groups: []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 1, max: 2}},
		jobs:   []simtest.JobSpec{fleetJob("web", 4, 3000, 500, nil)},
		after:  append([]simtest.Event{setMax("a", 10)}, fleetTicks(40)...),
		want:   map[string]int{"a": 4},
	}, {
		// One node at a time, and each joins before the next look.
		name:    "max_step with machines that join at once",
		scaling: &autoscaler.NodeScalingConfig{Pools: map[string]*autoscaler.NodePoolScaling{"default": {MaxStep: 1}}},
		groups:  []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 1, max: 10, join: -1}},
		jobs:    []simtest.JobSpec{fleetJob("web", 4, 3000, 500, nil)},
		want:    map[string]int{"a": 4},
	}, {
		// The nodes joined for 3 allocations; the group is scaled to 6 after they were
		// given up. A change of the count alone is no change of the job.
		name:   "a scaled job",
		groups: []*fleetGroup{{name: "gpu", node: gpu, start: 1, max: 10}},
		jobs: []simtest.JobSpec{fleetJob("train", 3, 500, 500, func(j *simtest.JobSpec) {
			j.Groups[0].Tasks[0].Devices = []simtest.RequestSpec{{Name: "nvidia/gpu", Count: 1}}
		})},
		after: append([]simtest.Event{{Kind: simtest.JobScale, Name: "train", Group: "g", Count: 6}}, fleetTicks(40)...),
		want:  map[string]int{"gpu": 6},
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := runFleet(t, 1, tc.scaling, tc.groups, tc.jobs, 60, tc.after...)
			t.Logf("scales %v, empty %v, reasons %q", f.scales(), f.empty, f.reasons)
			must.SliceEmpty(t, f.waiting)
			for name, want := range tc.want {
				must.Eq(t, want, f.scale(name), must.Sprint(name))
			}
		})
	}
}

// TestFleet_BrokenDriver: the driver that the job needs is unhealthy on every node of
// the group a, also on each new one. Nodes may be tried for its allocations, but not one
// after the other without an end. With a healthy node elsewhere that is full, the
// blocked evaluation does not say that all nodes were filtered out.
func TestFleet_BrokenDriver(t *testing.T) {
	for _, tc := range []struct {
		name          string
		start, others int
		scaleDown     bool
	}{
		{name: "no nodes at first"},
		{name: "a node at first", start: 1},
		{name: "a healthy group at its maximum", start: 1, others: 1},
		{name: "a healthy group at its maximum, no nodes at first", others: 1},
		{name: "the empty nodes are removed", start: 1, others: 1, scaleDown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: tc.start, max: 20, broken: true}}
			if tc.others > 0 {
				groups = append(groups, &fleetGroup{name: "b", node: fleetNode("dc1"), start: tc.others, max: tc.others})
			}
			if tc.scaleDown {
				groups[0].spec = map[string]any{"policy": map[string]any{"scale_down": map[string]any{}}}
			}
			f := runFleet(t, 1, nil, groups, []simtest.JobSpec{fleetJob("web", 3+tc.others, 3000, 500, nil)}, 480)
			t.Logf("scales %v, made %d, reasons %q", f.scales(), f.made, f.reasons)
			must.LessEq(t, tc.start+tc.others+3, f.made)
			h := f.history["a"]
			must.Eq(t, h[len(h)/2], h[len(h)-1], must.Sprint("the scale still changes after two hours"))
		})
	}
}

// TestFleet_ClassOfAnotherGroup: a job with a group for amd64 and one for any node. The
// nodes of arm are ineligible for the first group only, and the evaluation says of a
// class only whether some group can use it.
func TestFleet_ClassOfAnotherGroup(t *testing.T) {
	node := func(arch string) simtest.NodeSpec {
		n := fleetNode("dc1")
		n.Attr = map[string]string{"cpu.arch": arch}
		return n
	}
	job := fleetJob("web", 4, 3000, 500, func(j *simtest.JobSpec) {
		j.Groups[0].Constraints = []simtest.ConstraintSpec{{L: "${attr.cpu.arch}", Op: "=", R: "amd64"}}
		j.Groups = append(j.Groups, simtest.GroupSpec{Name: "any", Count: 2, Tasks: []simtest.TaskSpec{{Name: "main", CPU: 3000, MemoryMB: 100}}})
	})
	f := runFleet(t, 1, nil, []*fleetGroup{
		{name: "amd", node: node("amd64"), start: 2, max: 10},
		{name: "arm", node: node("arm64"), start: 1, max: 10},
	}, []simtest.JobSpec{job}, 60)
	t.Logf("scales %v, empty %v, reasons %q", f.scales(), f.empty, f.reasons)
	must.SliceEmpty(t, f.waiting)
	must.SliceEmpty(t, f.empty)
}

// TestFleet_NoMachines: one allocation waits, and one node would do. While the provider
// has no machine, or the operator does not run, the scale must stay at 2.
func TestFleet_NoMachines(t *testing.T) {
	for _, tc := range []struct {
		name  string
		group fleetGroup
	}{
		{"the provider has no capacity", fleetGroup{noCapacity: true}},
		{"the operator is down", fleetGroup{silent: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := tc.group
			g.name, g.node, g.start, g.max = "a", fleetNode("dc1"), 1, 20
			f := runFleet(t, 1, nil, []*fleetGroup{&g}, []simtest.JobSpec{fleetJob("web", 2, 3000, 500, nil)}, 30)
			t.Logf("scales %v", f.scales())
			must.Eq(t, 2, f.scale("a"))
		})
	}
}

// TestFleet_AddAndRemove runs four hours without a change of the load. The nodes are
// little used, but each is needed. A scale that goes down and up again more than once
// chases itself.
func TestFleet_AddAndRemove(t *testing.T) {
	down := map[string]any{"policy": map[string]any{"scale_down": map[string]any{}}}
	gpu := fleetNode("dc1")
	gpu.Devices = gpus(1)
	for _, tc := range []struct {
		name string
		node simtest.NodeSpec
		job  simtest.JobSpec
	}{
		{"static port", fleetNode("dc1"), fleetJob("proxy", 3, 200, 200, func(j *simtest.JobSpec) { j.Groups[0].StaticPorts = []int{80} })},
		{"devices", gpu, fleetJob("train", 3, 200, 200, func(j *simtest.JobSpec) {
			j.Groups[0].Tasks[0].Devices = []simtest.RequestSpec{{Name: "nvidia/gpu", Count: 1}}
		})},
		{"disk", fleetNode("dc1"), fleetJob("cache", 3, 200, 200, func(j *simtest.JobSpec) { j.Groups[0].DiskMB = 15000 })},
		// 3 nodes at 45 % would be 67 % on 2
		{"used", fleetNode("dc1"), fleetJob("web", 3, 1800, 200, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: tc.node, start: 3, min: 1, max: 10, spec: down}},
				[]simtest.JobSpec{tc.job}, 480)
			raises, lowers := f.moves("a")
			t.Logf("%d raises, %d lowerings: %v", raises, lowers, f.scales())
			must.LessEq(t, 1, lowers)
			must.SliceEmpty(t, f.waiting)
		})
	}
}

// TestFleet_RemovalKeepsThePlace: 6 nodes with 1 small allocation each go down to the
// fewest that stay below 40 % without one more: 6 * 600 = 3600 MHz are 30 % of 3 nodes
// (12000 MHz) and 45 % of 2, so 3 nodes are left, and all 6 allocations have a place.
func TestFleet_RemovalKeepsThePlace(t *testing.T) {
	down := map[string]any{"policy": map[string]any{"scale_down": map[string]any{}}}
	f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 6, min: 1, max: 10, spec: down}},
		[]simtest.JobSpec{fleetJob("web", 6, 600, 200, nil)}, 300)
	raises, lowers := f.moves("a")
	must.Eq(t, 0, raises)
	must.Eq(t, 3, lowers)
	must.Eq(t, 3, f.scale("a"))
	must.SliceEmpty(t, f.waiting)
	must.SliceEmpty(t, f.unhelped)
}

// TestFleet_DryRunGroup: the second group of the pool is new and a dry run, the default.
// The allocation needs one node, and only the first group gets one.
func TestFleet_DryRunGroup(t *testing.T) {
	f := runFleet(t, 1, nil, []*fleetGroup{
		{name: "a", node: fleetNode("dc1"), start: 2, max: 10},
		{name: "b", node: fleetNode("dc2"), start: 0, max: 10, spec: map[string]any{"enforce": false}},
	}, []simtest.JobSpec{fleetJob("web", 3, 3000, 500, nil)}, 60)
	t.Logf("scales %v, reasons %q", f.scales(), f.reasons)
	must.Eq(t, 3, f.scale("a"))
}

// TestFleet_PoolAtItsMaximum: a job of any pool may grow the groups of two pools. The
// first pool is at its max_nodes, the second is not.
func TestFleet_PoolAtItsMaximum(t *testing.T) {
	extra := fleetNode("dc1")
	extra.Pool = "extra"
	spill := map[string]any{"spill": true}
	f := runFleet(t, 1, &autoscaler.NodeScalingConfig{Pools: map[string]*autoscaler.NodePoolScaling{"default": {MaxNodes: 1}}},
		[]*fleetGroup{
			{name: "a", node: fleetNode("dc1"), start: 1, max: 10, spec: spill},
			{name: "b", node: extra, start: 2, max: 10, spec: spill},
		}, []simtest.JobSpec{fleetJob("web", 4, 3000, 500, func(j *simtest.JobSpec) { j.Pool = "all" })}, 60)
	t.Logf("scales %v, reasons %q", f.scales(), f.reasons)
	must.Eq(t, 3, f.scale("b"))
}

// TestFleet_JobsWithOwnNodes: two jobs under distinct_hosts share nodes with each other.
// 2 allocations of each need 2 nodes; one is there.
func TestFleet_JobsWithOwnNodes(t *testing.T) {
	own := func(j *simtest.JobSpec) {
		j.Constraints = []simtest.ConstraintSpec{{Op: "distinct_hosts", R: "true"}}
	}
	var jobs []simtest.JobSpec
	for i := range 4 {
		jobs = append(jobs, fleetJob(fmt.Sprintf("job%d", i), 3, 500, 200, own))
	}
	f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 1, max: 20}}, jobs, 40)
	t.Logf("scales %v, empty %v", f.scales(), f.empty)
	must.Eq(t, 3, f.scale("a"))
}

// TestFleet_CoresAreSortedSmall: 5 allocations of 3 cores (3000 MHz) and 5 of 1000 MHz
// fill 5 nodes of 4000 MHz, one of each on a node. The first node takes a pair. The
// demand sorts by the CPU without the cores, so the 4 small ones share a node, and the
// 4 large ones need 4 more.
func TestFleet_CoresAreSortedSmall(t *testing.T) {
	jobs := []simtest.JobSpec{
		fleetJob("cores", 5, 0, 100, func(j *simtest.JobSpec) { j.Groups[0].Tasks[0].Cores = 3 }),
		fleetJob("shares", 5, 1000, 100, nil),
	}
	f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 1, max: 20}}, jobs, 40)
	t.Logf("scales %v, empty %v, waiting %v", f.scales(), f.empty, f.waiting)
	must.Eq(t, 5, f.scale("a"))
}

// TestFleet_DistinctPropertyOfTwoGroups: the job may have 3 allocations in a datacenter,
// 1 is placed, so there is room for 2 of the 4 that wait: 2 nodes in the group that has one.
// The other group gets the one of its minimum.
func TestFleet_DistinctPropertyOfTwoGroups(t *testing.T) {
	job := fleetJob("web", 5, 3000, 500, func(j *simtest.JobSpec) {
		j.Constraints = []simtest.ConstraintSpec{{L: "${node.datacenter}", Op: "distinct_property", R: "3"}}
	})
	f := runFleet(t, 1, nil, []*fleetGroup{
		{name: "a", node: fleetNode("dc1"), start: 1, max: 20},
		{name: "b", node: fleetNode("dc1"), start: 0, max: 20},
	}, []simtest.JobSpec{job}, 40)
	t.Logf("scales %v, empty %v", f.scales(), f.empty)
	must.Eq(t, 3+1, f.scale("a")+f.scale("b"))
}

// TestFleet_SystemJobTakesTheRoom: a system job takes 500 of the 4000 MHz of each node,
// so an allocation of 3800 MHz fits none, and no node must be bought for it.
func TestFleet_SystemJobTakesTheRoom(t *testing.T) {
	f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 1, max: 20}}, []simtest.JobSpec{
		fleetJob("logs", 1, 500, 100, func(j *simtest.JobSpec) { j.Type = "system" }),
		fleetJob("big", 3, 3800, 500, nil),
	}, 40)
	t.Logf("scales %v, empty %v, unhelped %v, reasons %q", f.scales(), f.empty, f.unhelped, f.reasons)
	must.Eq(t, 1, f.scale("a"))
}

// TestFleet_DiskIsNotReported: the disk of a node is optional in the status of a group
// and in its spec. The work asks for 3000 MHz, and 1 of 2 allocations waits.
func TestFleet_DiskIsNotReported(t *testing.T) {
	f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 1, max: 20, noDisk: true}},
		[]simtest.JobSpec{fleetJob("web", 2, 3000, 500, nil)}, 20)
	t.Logf("scales %v, reasons %q", f.scales(), f.reasons)
	must.Eq(t, 2, f.scale("a"))
}
