// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
)

func hook(name string) simtest.Event { return simtest.Event{Kind: fleetHook, Name: name} }

func setHooks(t *testing.T, hooks map[string]func(*fleet, *simtest.Sim) error) {
	t.Helper()
	fleetHooks = hooks
	t.Cleanup(func() { fleetHooks = nil })
}

// limitedFleet is a fleet of 3 to 6 groups in 3 datacenters and 2 pools, with random
// limits, windows, dry runs, a headroom and a scale down.
type limitedFleet struct {
	scaling *autoscaler.NodeScalingConfig
	groups  []*fleetGroup
	jobs    []simtest.JobSpec
	after   []simtest.Event
	windows map[string]int // the maximum in the first 30 minutes of each hour, by group
	pools   map[string]*autoscaler.NodePoolScaling
}

func newLimitedFleet(seed uint64, dryRuns bool) limitedFleet {
	shape := openWork
	if seed%3 != 0 {
		shape = simpleWork
	}
	g := simtest.NewGen(seed, simtest.Config{Shape: shape})
	l := limitedFleet{windows: map[string]int{}, pools: map[string]*autoscaler.NodePoolScaling{}}
	names := []string{"default", "extra"}
	total := map[string]int{}
	for i := range g.Between(3, 6) {
		n := g.Node("")
		n.Pool, n.DC, n.Class = names[g.IntN(2)], fmt.Sprintf("dc%d", 1+i%3), fmt.Sprintf("class%d", i)
		n.CPU, n.Cores = max(n.CPU, 2000), max(n.Cores, 2)
		n.MinDynamicPort, n.MaxDynamicPort, n.ReservedPorts = 0, 0, ""
		group := &fleetGroup{name: fmt.Sprintf("group%d", i), node: n, start: g.Between(1, 3), join: g.Between(1, 5)}
		group.min, group.max = g.Between(0, 1), g.Between(3, 12)
		group.spec = map[string]any{"spill": g.IntN(2) == 0, "headroom_nodes": float64(g.IntN(3)), "weight": float64(1 + g.IntN(3)), "priority": float64(g.IntN(3))}
		if g.IntN(2) == 0 {
			group.spec["policy"] = map[string]any{"scale_down": map[string]any{}}
		}
		if g.IntN(3) == 0 {
			l.windows[group.name] = 3
			group.spec["schedule"] = map[string]any{"low": map[string]any{"start": "0 * * * *", "duration": "30m", "max": 3.0}}
		}
		if g.IntN(3) == 0 && dryRuns {
			group.spec["enforce"] = false
		}
		total[n.Pool] += group.start
		l.groups = append(l.groups, group)
	}
	expanders := []string{"spread", "fill", "priority", "weighted"}
	for _, name := range names {
		p := &autoscaler.NodePoolScaling{Expander: expanders[g.IntN(4)], ReserveDatacenterLoss: g.IntN(3) == 0}
		if g.IntN(2) == 0 {
			p.MaxNodes = total[name] + g.IntN(6)
		}
		if g.IntN(2) == 0 {
			p.MaxStep = g.Between(1, 3)
		}
		l.pools[name] = p
	}
	l.scaling = &autoscaler.NodeScalingConfig{Pools: l.pools}
	for i := range g.Between(2, 5) {
		j := g.Job(fmt.Sprintf("job%d", i))
		j.Pool = []string{"default", "extra", "all"}[g.IntN(3)]
		if seed%3 != 0 {
			j.Groups[0].Count += g.IntN(20)
		}
		for k := range j.DCs {
			j.DCs[k] = fmt.Sprintf("dc%d", 1+g.IntN(3))
		}
		l.jobs = append(l.jobs, j)
	}
	// Leaders come and go, and a provider has no machines for a while.
	for range 6 {
		l.after = append(l.after, hook([]string{"leader", "refuse", "make"}[g.IntN(3)]))
		l.after = append(l.after, fleetTicks(g.Between(3, 25))...)
	}
	l.after = append(l.after, hook("make"))
	l.after = append(l.after, fleetTicks(80)...)
	return l
}

func limitHooks() map[string]func(*fleet, *simtest.Sim) error {
	refuse := func(on bool) func(*fleet, *simtest.Sim) error {
		return func(f *fleet, _ *simtest.Sim) error {
			f.groups[0].noCapacity = on
			return nil
		}
	}
	return map[string]func(*fleet, *simtest.Sim) error{"leader": newLeader, "refuse": refuse(true), "make": refuse(false)}
}

// isSetBack reports whether the look set the scale of the group back to the nodes that it
// has, as the operator found none that may go. That asks for no node, so a window or a
// max_step does not hold it.
func (f *fleet) isSetBack(name string, look int) bool {
	h := f.history[name]
	return look >= 2 && h[look] <= h[look-2] && slices.ContainsFunc(f.decisions, func(d string) bool {
		return strings.HasPrefix(d, fmt.Sprintf("tick %d: the operator vetoed the scale down", look)) && strings.HasSuffix(d, "/"+name+")")
	})
}

// checkLimits checks each look: one is made at the start of a tick.
func (l limitedFleet) checkLimits(t *testing.T, seed uint64, f *fleet) (raised int) {
	t.Helper()
	fail := func(tick int, format string, args ...any) {
		t.Errorf("seed %d, tick %d: %s\nscales %s\npools %+v %+v", seed, tick, fmt.Sprintf(format, args...), f.scales(), *l.pools["default"], *l.pools["extra"])
	}
	for i := range f.ticks {
		added, total := map[string]int{}, map[string]int{}
		for _, g := range l.groups {
			was, is := g.start, int(f.history[g.name][i])
			if i > 0 {
				was = int(f.history[g.name][i-1])
			}
			total[g.node.Pool] += is
			if g.spec["enforce"] == false && is != was {
				fail(i+1, "the dry run %s went from %d to %d", g.name, was, is)
			}
			if is > was && f.isSetBack(g.name, i) {
				continue
			}
			added[g.node.Pool] += max(is-was, 0)
			minute := time.Duration(i) * fleetInterval % time.Hour
			if low, ok := l.windows[g.name]; ok && is > was && is > low && minute < 29*time.Minute {
				fail(i+1, "%s went from %d to %d in a window with the maximum %d", g.name, was, is, low)
			}
		}
		for name, p := range l.pools {
			raised += added[name]
			if p.MaxNodes > 0 && added[name] > 0 && total[name] > p.MaxNodes {
				fail(i+1, "the pool %s has %d nodes", name, total[name])
			}
			if p.MaxStep > 0 && added[name] > p.MaxStep {
				fail(i+1, "the pool %s got %d nodes in one look", name, added[name])
			}
		}
	}
	return raised
}

// TestFleet_RandomLimits checks what a person set, at each look: min, max, max_nodes,
// max_step, the maximum of a window, and that a dry run changes nothing.
func TestFleet_RandomLimits(t *testing.T) {
	setHooks(t, limitHooks())
	raised, waits := 0, 0
	first, last := fleetSeeds(t, 25)
	for seed := first; seed < last; seed++ {
		l := newLimitedFleet(seed, true)
		f := runFleet(t, seed, l.scaling, l.groups, l.jobs, 20, l.after...)
		raised += l.checkLimits(t, seed, f)
		if l.pools["default"].MaxNodes == 0 && l.pools["extra"].MaxNodes == 0 && len(l.windows) == 0 && len(f.givenUp()) > 0 {
			waits++
			t.Logf("seed %d: waiting %q, scales %s, reasons %q", seed, f.givenUp(), f.scales(), f.reasons)
		}
	}
	t.Logf("%d nodes asked for; work given up in %d runs", raised, waits)
	must.Positive(t, raised)
	must.Eq(t, 0, waits)
}

// TestFleet_DryRunChangesNothing compares a fleet that has dry run groups without
// nodes with the same one where these groups are in a pool that no job uses: the others
// must have the same scale at each look. They cannot be left out, as each object moves
// the index of the state, and with it the order in which the scheduler looks at nodes.
// For the same reason what the autoscaler writes for them takes no new index: a dry run
// that work waits for tells more, and other places for the work are not what is tested.
func TestFleet_DryRunChangesNothing(t *testing.T) {
	setHooks(t, limitHooks())
	first, last := fleetSeeds(t, 25)
	reports, noisy := 0, 0
	for seed := first; seed < last; seed++ {
		run := func(with bool) *fleet {
			l := newLimitedFleet(seed, false)
			{
				for i, g := range slices.Clone(l.groups[:2]) {
					dry := *g
					dry.name, dry.start, dry.min = fmt.Sprintf("a-dry%d", i), 0, 0
					dry.spec = maps.Clone(g.spec)
					dry.spec["enforce"] = false
					dry.keepsIndex = true
					if !with {
						dry.node.Pool = "unused"
					}
					l.groups = append(l.groups, &dry)
				}
			}
			return runFleet(t, seed, l.scaling, l.groups, l.jobs, 20, l.after...)
		}
		without, with := run(false), run(true)
		if again := run(false); again.scales() != without.scales() {
			t.Logf("seed %d: two equal runs differ\n%s\n%s", seed, without.scales(), again.scales())
			noisy++
			continue
		}
		for name, h := range without.history {
			if !slices.Equal(h, with.history[name]) {
				t.Errorf("seed %d: %s differs\nwithout %s\nwith    %s", seed, name, without.scales(), with.scales())
				if last-first == 1 {
					t.Logf("pools %+v %+v\nWITHOUT\n%s\nWITH\n%s\n%q", *without.scaling.Pools["default"], *without.scaling.Pools["extra"], strings.Join(without.decisions[:min(8, len(without.decisions))], "\n"), strings.Join(with.decisions[:min(12, len(with.decisions))], "\n"), with.reasons)
				}
				break
			}
		}
		reports += len(with.reasons)
	}
	t.Logf("%d of %d seeds are not repeatable", noisy, last-first)
	must.Positive(t, reports)
}

func scaleDownSpec() map[string]any {
	return map[string]any{"policy": map[string]any{"scale_down": map[string]any{}}}
}

// brokenFleet has a full healthy group and one whose driver is broken on each node: its first one says
// nothing of the work, so one more is tried, and that is all.
func brokenFleet() []*fleetGroup {
	return []*fleetGroup{
		{name: "a", node: fleetNode("dc1"), start: 0, max: 30, broken: true},
		{name: "b", node: fleetNode("dc1"), start: 1, max: 1},
	}
}

// TestFleet_NewVersionsOfStuckWork: 3 allocations wait that no node of the group can
// run, and the job is registered again each 15 minutes, 6 times. The empty nodes of the
// first try are still there: nothing says that more would help.
func TestFleet_NewVersionsOfStuckWork(t *testing.T) {
	var after []simtest.Event
	for rev := range 6 {
		job := fleetJob("web", 4, 3000, 500, func(j *simtest.JobSpec) { j.Rev = rev + 1 })
		after = append(after, simtest.Event{Kind: simtest.JobRegister, Job: &job})
		after = append(after, fleetTicks(30)...)
	}
	f := runFleet(t, 1, nil, brokenFleet(), []simtest.JobSpec{fleetJob("web", 4, 3000, 500, nil)}, 30, after...)
	t.Logf("scales %s, empty %d", f.scales(), len(f.empty))
	must.LessEq(t, 2+6, f.scale("a"))
}

// TestFleet_NewLeaders: a new leader each 5 minutes buys nothing more for work that
// was given up.
func TestFleet_NewLeaders(t *testing.T) {
	setHooks(t, limitHooks())
	var after []simtest.Event
	for range 12 {
		after = append(append(after, hook("leader")), fleetTicks(10)...)
	}
	f := runFleet(t, 1, nil, brokenFleet(), []simtest.JobSpec{fleetJob("web", 4, 3000, 500, nil)}, 30, after...)
	t.Logf("scales %s", f.scales())
	must.Eq(t, 2, f.scale("a"))
}

// TestFleet_OneImmovableAllocation: 5 nodes at 5 %, and one of them has the only
// allocation that is bound to it. The other 4 nodes have 2 each that can run anywhere:
// they fit on one node, so 3 nodes are too many.
func TestFleet_OneImmovableAllocation(t *testing.T) {
	run := func(t *testing.T, web int, change func(*fleetGroup)) (*fleet, map[string]any) {
		g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: 5, min: 1, max: 5, spec: scaleDownSpec()}
		if change != nil {
			change(g)
		}
		bound := func(name, node, op string, count, cpu int) simtest.JobSpec {
			return fleetJob(name, count, cpu, 100, func(j *simtest.JobSpec) {
				j.Constraints = []simtest.ConstraintSpec{{L: "${node.unique.name}", Op: op, R: node}}
				j.Groups[0].Spreads = []simtest.SpreadSpec{{Attribute: "${node.unique.name}", Weight: 100}}
			})
		}
		jobs := []simtest.JobSpec{bound("pinned", "a-1", "=", 1, 200)}
		if web > 0 {
			jobs = append(jobs, bound("web", "a-1", "!=", web, 100))
		} else {
			for i := 2; i <= 5; i++ {
				jobs = append(jobs, bound(fmt.Sprintf("pinned%d", i), fmt.Sprintf("a-%d", i), "=", 2, 100))
			}
		}
		f := runFleet(t, 1, nil, []*fleetGroup{g}, jobs, 480)
		t.Logf("scales %s, reasons %q", f.scales(), f.reasons)
		obj, err := f.object("a")
		must.NoError(t, err)
		must.SliceEmpty(t, f.waiting)
		must.SliceEmpty(t, f.unhelped)
		held := map[string]any{}
		for _, raw := range obj.Status["conditions"].([]any) {
			if c := raw.(map[string]any); c["type"] == "ScaleDownHeld" {
				held = c
			}
		}
		t.Logf("held %v", held)
		return f, held
	}
	t.Run("another node goes", func(t *testing.T) {
		f, held := run(t, 8, nil)
		// The rest is one node for each of the two jobs, and none of them may go.
		must.Eq(t, 2, f.scale("a"))
		must.Eq(t, []string{"a-1"}, slices.DeleteFunc(slices.Clone(f.nodes["a"]), func(name string) bool { return name != "a-1" }))
		must.Eq(t, "True", held["status"])
	})
	// It takes the node with the fewest allocations, so the scale must not be lowered.
	t.Run("an operator that does not know the list", func(t *testing.T) {
		f, held := run(t, 8, func(g *fleetGroup) { g.oldOperator = true })
		must.Eq(t, 5, f.scale("a"))
		must.Eq(t, "True", held["status"])
	})
	t.Run("no node may go", func(t *testing.T) {
		f, held := run(t, 0, nil)
		must.Eq(t, 5, f.scale("a"))
		must.Len(t, 1, f.reasons)
		must.Eq(t, "True", held["status"])
		must.StrContains(t, held["message"].(string), "work on its nodes has no other place")
	})
}

// TestFleet_CapacityReturns: the provider refuses for 4 minutes and then has machines.
// The other group is full, so the work waits for this one: it gets its one node.
func TestFleet_CapacityReturns(t *testing.T) {
	for _, minutes := range []int{1, 4, 30} {
		t.Run(fmt.Sprintf("%d minutes", minutes), func(t *testing.T) {
			setHooks(t, limitHooks())
			f := runFleet(t, 1, nil, []*fleetGroup{
				{name: "a", node: fleetNode("dc1"), start: 1, max: 20, noCapacity: true},
				{name: "b", node: fleetNode("dc1"), start: 1, max: 1},
			}, []simtest.JobSpec{fleetJob("web", 4, 3000, 500, nil)}, 2*minutes, append([]simtest.Event{hook("make")}, fleetTicks(20)...)...)
			t.Logf("scales %s", f.scales())
			must.SliceEmpty(t, f.waiting)
			must.Eq(t, 3, f.scale("a"))
			must.SliceEmpty(t, f.empty)
		})
	}
}

// TestFleet_RefusedAndRaisedByHand: the group is refused and another took its work, so
// its ask is taken back. A person sets its scale to 5, also while it is refused: it stays.
func TestFleet_RefusedAndRaisedByHand(t *testing.T) {
	setHooks(t, map[string]func(*fleet, *simtest.Sim) error{
		"by hand": func(f *fleet, _ *simtest.Sim) error {
			_, err := fleetScaler{f}.ScaleObject(&structs.CustomObjectScaleRequest{Name: "a", Replicas: 5})
			return err
		},
		"make": limitHooks()["make"],
	})
	after := append([]simtest.Event{hook("by hand")}, fleetTicks(40)...)
	after = append(append(after, hook("make")), fleetTicks(20)...)
	f := runFleet(t, 1, nil, []*fleetGroup{
		{name: "a", node: fleetNode("dc1"), start: 1, max: 20, noCapacity: true},
		{name: "b", node: fleetNode("dc2"), start: 1, max: 20},
	}, []simtest.JobSpec{fleetJob("web", 4, 3000, 500, nil)}, 20, after...)
	t.Logf("scales %s\n%s", f.scales(), strings.Join(f.decisions, "\n"))
	must.Eq(t, 5, f.scale("a"))
	must.SliceEmpty(t, f.waiting)
}

// reserveFleet is a pool that keeps a reserve for the loss of a datacenter: 4 nodes in
// dc1 are full, so the group in dc2 wants 4 free ones.
func reserveFleet(more ...*fleetGroup) (*autoscaler.NodeScalingConfig, []*fleetGroup, []simtest.JobSpec) {
	groups := append([]*fleetGroup{
		{name: "a", node: fleetNode("dc1"), start: 4, max: 4},
		{name: "b", node: fleetNode("dc2"), start: 1, max: 20},
	}, more...)
	web := fleetJob("web", 4, 3900, 500, func(j *simtest.JobSpec) { j.DCs = []string{"dc1"} })
	return &autoscaler.NodeScalingConfig{Pools: map[string]*autoscaler.NodePoolScaling{
		"default": {ReserveDatacenterLoss: true}}}, groups, []simtest.JobSpec{web}
}

// TestFleet_ReserveIsBoughtOnce: whatever time a node takes to join, the reserve and a headroom in
// percent are bought once. A node that joined was not on its way any more and not in the gauges yet,
// so they were bought again when the cooldown (10 looks) ended just then.
func TestFleet_ReserveIsBoughtOnce(t *testing.T) {
	for _, join := range []int{1, 3, 5, 7, 8, 9, 10, 11, 12, 14, 20} {
		t.Run(fmt.Sprintf("reserve, %d looks", join), func(t *testing.T) {
			scaling, groups, jobs := reserveFleet()
			groups[1].join = join
			f := runFleet(t, 1, scaling, groups, jobs, 80)
			t.Logf("scales %s", f.scales())
			must.Eq(t, 4, f.scale("b"))
		})
		t.Run(fmt.Sprintf("headroom, %d looks", join), func(t *testing.T) {
			// 4 nodes are full: 4 more are half of the 8.
			f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 4, max: 20, join: join,
				spec: map[string]any{"headroom_percent": 50.0}}}, []simtest.JobSpec{fleetJob("web", 4, 3900, 500, nil)}, 160)
			t.Logf("scales %s", f.scales())
			must.Eq(t, 8, f.scale("a"))
		})
	}
}

// TestFleet_DryRunAndReserve: a dry run group makes no nodes, so it can take no part of
// the reserve, and that it is in a bad state takes the reserve from no other.
func TestFleet_DryRunAndReserve(t *testing.T) {
	dry := func(name string, change func(*fleetGroup)) *fleetGroup {
		g := &fleetGroup{name: name, node: fleetNode("dc3"), start: 1, max: 20, spec: map[string]any{"enforce": false}}
		if change != nil {
			change(g)
		}
		return g
	}
	for _, tc := range []struct {
		name string
		more []*fleetGroup
	}{
		{name: "no dry run"},
		{name: "a dry run", more: []*fleetGroup{dry("c", nil)}},
		{name: "a dry run of weight 9", more: []*fleetGroup{dry("c", func(g *fleetGroup) { g.spec = map[string]any{"enforce": false, "weight": 9.0} })}},
		{name: "a dry run without a node", more: []*fleetGroup{dry("c", func(g *fleetGroup) { g.start = 0 })}},
		{name: "a dry run that wants nodes and gets none", more: []*fleetGroup{dry("c", func(g *fleetGroup) {
			g.spec = map[string]any{"enforce": false, "replicas": 6.0}
			g.noCapacity = true
		})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scaling, groups, jobs := reserveFleet(tc.more...)
			f := runFleet(t, 1, scaling, groups, jobs, 60)
			t.Logf("scales %s", f.scales())
			must.Between(t, 4, f.scale("b"), 6)
		})
	}
}

// TestFleet_WorstCasePurchase: 10 allocations wait that no node of 3 groups can run.
func TestFleet_WorstCasePurchase(t *testing.T) {
	var groups []*fleetGroup
	for _, name := range []string{"a", "b", "c"} {
		groups = append(groups, &fleetGroup{name: name, node: fleetNode("dc1"), max: 50, broken: true})
	}
	groups = append(groups, &fleetGroup{name: "ok", node: fleetNode("dc1"), start: 1, max: 1})
	f := runFleet(t, 1, nil, groups, []simtest.JobSpec{fleetJob("web", 11, 3000, 500, nil)}, 240)
	t.Logf("scales %s, made %d", f.scales(), f.made)
	must.LessEq(t, 3*2, f.scale("a")+f.scale("b")+f.scale("c"))
}

// TestFleet_RepairedAfterScaleDown: the group was given up, the scale down took its
// broken nodes away, and then a person repairs its image. No node is left that the
// operator would replace, and a new one would take the work.
func TestFleet_RepairedAfterScaleDown(t *testing.T) {
	setHooks(t, map[string]func(*fleet, *simtest.Sim) error{"repair": repair})
	groups := brokenFleet()
	groups[0].spec = scaleDownSpec()
	f := runFleet(t, 1, nil, groups, []simtest.JobSpec{fleetJob("web", 4, 3000, 500, nil)}, 300,
		append([]simtest.Event{hook("repair")}, fleetTicks(240)...)...)
	t.Logf("scales %s, waiting %q, reasons %q", f.scales(), f.waiting, f.reasons)
	must.SliceEmpty(t, f.waiting)
}

// TestFleet_TemplateChangedWithNodesLeft: the template of a group that was given up
// changes while empty nodes of the old one are still there. The last of them goes, and
// then one new node is tried: the raise for it must not keep the old one.
func TestFleet_TemplateChangedWithNodesLeft(t *testing.T) {
	for _, isRepaired := range []bool{false, true} {
		t.Run(fmt.Sprintf("repaired %t", isRepaired), func(t *testing.T) {
			setHooks(t, map[string]func(*fleet, *simtest.Sim) error{"change": func(f *fleet, s *simtest.Sim) error {
				err := repair(f, s)
				f.groups[0].broken = !isRepaired
				return err
			}})
			groups := brokenFleet()
			groups[0].spec = scaleDownSpec()
			f := runFleet(t, 1, nil, groups, []simtest.JobSpec{fleetJob("web", 4, 3000, 500, nil)}, 45,
				append([]simtest.Event{hook("change")}, fleetTicks(480)...)...)
			t.Logf("scales %s, made %d, waiting %q", f.scales(), f.made, f.waiting)
			if isRepaired {
				must.SliceEmpty(t, f.waiting)
				return
			}
			must.Eq(t, 1+2+1, f.made)
			must.Eq(t, 1, f.scale("a"))
			changes := 0
			for i, n := range f.history["a"] {
				if i > 0 && n != f.history["a"][i-1] {
					changes++
				}
			}
			must.LessEq(t, 5, changes)
		})
	}
}

// TestFleet_GivenUpIsNamed: one group is given up for the work and the other is at its
// maximum. What the work waits for names both.
func TestFleet_GivenUpIsNamed(t *testing.T) {
	f := runFleet(t, 1, nil, brokenFleet(), []simtest.JobSpec{fleetJob("web", 4, 3000, 500, nil)}, 60)
	t.Logf("scales %s, reasons %q", f.scales(), f.reasons)
	last := f.reasons[len(f.reasons)-1]
	must.StrContains(t, last, "is at its maximum")
	must.StrContains(t, last, "the node group a was raised to 2 nodes for it")
}

// repair changes the parameters of the nodes of the first group; its next nodes are sound.
func repair(f *fleet, _ *simtest.Sim) error {
	f.groups[0].broken = false
	old, err := f.object(f.groups[0].name)
	if err != nil {
		return err
	}
	obj := old.Copy()
	obj.Spec["node"] = map[string]any{"parameters": map[string]any{"image": "fixed"}}
	obj.Generation++
	return f.sim.State.UpsertCustomObject(structs.MsgTypeTestSetup, f.sim.Next(), obj, old.ModifyIndex)
}
