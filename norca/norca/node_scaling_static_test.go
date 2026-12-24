// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/shoenig/test/must"
)

// The nodes that no provider made and that stand by for node groups (norca.scale_standby).

type hookFunc = func(*fleet, *simtest.Sim) error

// staticNode is the hook that adds a node which names the groups.
func staticNode(name, groups string, change func(*simtest.NodeSpec)) hookFunc {
	return func(_ *fleet, s *simtest.Sim) error {
		spec := fleetNode("dc1")
		spec.Name, spec.Meta = name, map[string]string{structs.NodeMetaScaleStandby: groups}
		if change != nil {
			change(&spec)
		}
		n := spec.Build()
		n.StatusUpdatedAt = time.Now().Unix()
		if err := s.State.UpsertNode(structs.NodeRegisterRequestType, s.Next(), n); err != nil {
			return err
		}
		s.NodeEvals(n)
		return nil
	}
}

// changeStatic is the hook that changes the node with the name.
func changeStatic(name string, change func(*structs.Node)) hookFunc {
	return func(_ *fleet, s *simtest.Sim) error {
		n := s.Node(name).Copy()
		change(n)
		if err := s.State.UpsertNode(structs.NodeRegisterRequestType, s.Next(), n); err != nil {
			return err
		}
		s.NodeEvals(n)
		return nil
	}
}

func staticDown(name string) hookFunc {
	return changeStatic(name, func(n *structs.Node) { n.Status = structs.NodeStatusDown })
}

func staticUp(name string) hookFunc {
	return changeStatic(name, func(n *structs.Node) { n.Status = structs.NodeStatusReady })
}

// staticGroup is a group of dc1 that starts without a node of its own.
func staticGroup(name string, fields map[string]any) *fleetGroup {
	return &fleetGroup{name: name, node: fleetNode("dc1"), max: 20, spec: standbySpec(mergeMin(fields))}
}

// mergeMin gives the group the minimum that is the default of the kind.
func mergeMin(fields map[string]any) map[string]any {
	out := map[string]any{"min": 1.0}
	for k, v := range fields {
		out[k] = v
	}
	return out
}

func minOf(n int) map[string]any  { return map[string]any{"min": float64(n)} }
func headOf(n int) map[string]any { return map[string]any{"headroom_nodes": float64(n)} }

// TestFleet_StaticFromNothing starts with a cluster without a node and without work. The
// base are nodes of the operator of the cluster, nodes at the provider, or both; then a
// job comes.
func TestFleet_StaticFromNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		statics int
		fields  map[string]any
		// base and all are the nodes that the group has before the work and with it.
		base, all int
	}{
		{"nothing is set", 0, nil, 1, 3},
		{"at the provider", 0, map[string]any{"min": 2.0, "headroom_nodes": 2.0}, 2, 5},
		{"more headroom at the provider", 0, headOf(3), 3, 6},
		{"own nodes", 1, nil, 0, 2},
		{"own nodes for the headroom", 2, headOf(2), 0, 3},
		{"both", 1, map[string]any{"min": 2.0, "headroom_nodes": 2.0}, 1, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s seen
			hooks := map[string]hookFunc{"look": s.hook}
			var events []simtest.Event
			for i := range tc.statics {
				name := fmt.Sprintf("static-%d", i)
				hooks[name] = staticNode(name, "a", nil)
				events = append(events, hook(name))
			}
			setHooks(t, hooks)
			events = slices.Concat(events, fleetTicks(60), []simtest.Event{hook("look"), jobEvent(fleetJob("web", 3, 3000, 500, nil))},
				fleetTicks(120), []simtest.Event{hook("look")})
			f := runFleet(t, 1, nil, []*fleetGroup{staticGroup("a", tc.fields)}, nil, 0, events...)
			t.Logf("empty %v, scale %v, %s, reasons %q", s.empty, s.scale, f.scales(), f.reasons)
			must.Eq(t, []int{tc.base, tc.all}, s.scale)
			must.SliceEmpty(t, f.waiting)
		})
	}
}

// TestFleet_StaticIsGone: the node of the operator goes for good. The group buys its
// minimum, and the work of the node goes there.
func TestFleet_StaticIsGone(t *testing.T) {
	setHooks(t, map[string]hookFunc{
		"add":  staticNode("static", "a", nil),
		"down": staticDown("static"),
		"gone": func(_ *fleet, s *simtest.Sim) error {
			return s.State.DeleteNode(structs.MsgTypeTestSetup, s.Next(), []string{s.Node("static").ID})
		},
	})
	for _, work := range []int{0, 1} {
		events := append([]simtest.Event{hook("add")}, fleetTicks(20)...)
		if work > 0 {
			events = append(events, jobEvent(fleetJob("web", work, 3000, 500, nil)))
		}
		events = slices.Concat(events, fleetTicks(60), []simtest.Event{hook("down")}, fleetTicks(10), []simtest.Event{hook("gone")}, fleetTicks(4*hour))
		f := runFleet(t, 1, nil, []*fleetGroup{staticGroup("a", nil)}, nil, 0, events...)
		t.Logf("scales %s", f.scales())
		must.Eq(t, 1, f.scale("a"))
		must.Eq(t, 1, f.made)
		must.SliceEmpty(t, f.waiting)
	}
}

// TestFleet_StaticFirstNode: only nodes of the operator are there, which can be other
// hardware. The work buys one node, in one group, and the rest when it is ready.
func TestFleet_StaticFirstNode(t *testing.T) {
	setHooks(t, map[string]hookFunc{
		"small": staticNode("static", "a, b", func(n *simtest.NodeSpec) { n.CPU, n.MemoryMB = 500, 500 }),
	})
	events := slices.Concat([]simtest.Event{hook("small")}, fleetTicks(5), []simtest.Event{jobEvent(fleetJob("web", 6, 3000, 500, nil))}, fleetTicks(60))
	f := runFleet(t, 1, nil, []*fleetGroup{staticGroup("a", nil), staticGroup("b", nil)}, nil, 0, events...)
	t.Logf("scales %s, reasons %q", f.scales(), f.reasons)
	must.SliceEmpty(t, f.waiting)
	must.Eq(t, 6, f.made)
	first := 0
	for i, n := range f.history["a"] {
		if first = int(n + f.history["b"][i]); first > 0 {
			break
		}
	}
	must.Eq(t, 1, first)
}

// TestFleet_StaticForGroups: one node stands by for two and for three groups, whatever
// their order is. When work takes it, each group buys what its own settings ask for, once.
// When it goes and comes back, each has its minimum meanwhile. A new leader changes none
// of it.
func TestFleet_StaticForGroups(t *testing.T) {
	for _, list := range []string{"a,b", " c , a,b,a,", "b,c,a"} {
		for _, isNew := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q new leader %t", list, isNew), func(t *testing.T) {
				names := []string{"a", "b"}
				if len(list) > 3 {
					names = append(names, "c")
				}
				scales := map[string][]int{}
				setHooks(t, map[string]hookFunc{
					"add":  staticNode("static", list, nil),
					"down": staticDown("static"),
					"up":   staticUp("static"),
					"look": func(f *fleet, s *simtest.Sim) error {
						for _, name := range names {
							scales[name] = append(scales[name], f.scale(name))
						}
						if isNew {
							return newLeader(f, s)
						}
						return nil
					},
				})
				var groups []*fleetGroup
				for i, name := range names {
					groups = append(groups, staticGroup(name, headOf((i+1)%2))) // a and c: 1, b: 0
				}
				pinned := func(j *simtest.JobSpec) {
					j.Constraints = []simtest.ConstraintSpec{{L: "${node.unique.name}", Op: "=", R: "static"}}
				}
				look := []simtest.Event{hook("look")}
				f := runFleet(t, 1, nil, groups, nil, 0, slices.Concat(
					[]simtest.Event{hook("add")}, fleetTicks(60), look,
					[]simtest.Event{jobEvent(fleetJob("web", 1, 3500, 500, pinned))}, fleetTicks(60), look,
					[]simtest.Event{stopEvent("web")}, fleetTicks(4*hour), look,
					[]simtest.Event{hook("down")}, fleetTicks(60), look,
					[]simtest.Event{hook("up")}, fleetTicks(6*hour), look)...)
				t.Logf("%s, reasons %q", f.scales(), f.reasons)
				must.SliceEmpty(t, f.reasons)
				for i, name := range names {
					// Without the node: the minimum, which is the headroom as well.
					must.Eq(t, []int{0, (i + 1) % 2, 0, 1, 0}, scales[name], must.Sprint(name))
				}
			})
		}
	}
}

// TestFleet_StaticOverlap: two nodes stand by, one for a and b, one for b and c.
func TestFleet_StaticOverlap(t *testing.T) {
	setHooks(t, map[string]hookFunc{
		"one": staticNode("static-1", "a,b", nil),
		"two": staticNode("static-2", "c,b", nil),
	})
	groups := []*fleetGroup{staticGroup("a", minOf(2)), staticGroup("b", minOf(2)), staticGroup("c", headOf(2))}
	f := runFleet(t, 1, nil, groups, nil, 0, append([]simtest.Event{hook("one"), hook("two")}, fleetTicks(120)...)...)
	t.Logf("%s", f.scales())
	must.Eq(t, []int{1, 0, 1}, []int{f.scale("a"), f.scale("b"), f.scale("c")})
}

// TestFleet_StaticFlaps: the node goes and comes each few minutes. That buys one node, and
// none is removed while it is not steady.
func TestFleet_StaticFlaps(t *testing.T) {
	setHooks(t, map[string]hookFunc{
		"add":  staticNode("static", "a", nil),
		"down": staticDown("static"),
		"up":   staticUp("static"),
	})
	for _, fields := range []map[string]any{nil, headOf(1)} {
		events := append([]simtest.Event{hook("add")}, fleetTicks(20)...)
		for range 24 {
			events = slices.Concat(events, []simtest.Event{hook("down")}, fleetTicks(10), []simtest.Event{hook("up")}, fleetTicks(30))
		}
		f := runFleet(t, 1, nil, []*fleetGroup{staticGroup("a", fields)}, nil, 0, events...)
		t.Logf("scales %s", f.scales())
		must.Eq(t, 1, f.made)
		must.Eq(t, 1, f.scale("a"))
	}
}

// TestFleet_StaticDoesNotCount: a node of another pool or datacenter, one that names a
// group that is not there, and one that a provider made. The name that is right in the
// list counts all the same, and the reason tells no name of a node.
func TestFleet_StaticDoesNotCount(t *testing.T) {
	for _, tc := range []struct {
		name, groups string
		change       func(*simtest.NodeSpec)
		want         int
		reason       string
	}{
		{"right", "a", nil, 0, ""},
		{"empty names", " ,, ", nil, 1, ""},
		{"another pool", "a", func(n *simtest.NodeSpec) { n.Pool = "other" }, 1, "not in its node pool and datacenter"},
		{"another datacenter", "a", func(n *simtest.NodeSpec) { n.DC = "dc2" }, 1, "not in its node pool and datacenter"},
		{"no such group", "nobody", nil, 1, "there is no such group"},
		{"one name is wrong", "nobody,a", nil, 0, "there is no such group"},
		{"made by a provider", "a", func(n *simtest.NodeSpec) { n.Meta[structs.NodeMetaNodeGroup] = "x" }, 1, "a provider made"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHooks(t, map[string]hookFunc{"add": staticNode("static", tc.groups, tc.change)})
			f := runFleet(t, 1, nil, []*fleetGroup{staticGroup("a", nil)}, nil, 0, append([]simtest.Event{hook("add")}, fleetTicks(40)...)...)
			t.Logf("%s, reasons %q", f.scales(), f.reasons)
			must.Eq(t, tc.want, f.scale("a"))
			if tc.reason == "" {
				must.SliceEmpty(t, f.reasons)
				return
			}
			must.Len(t, 1, f.reasons)
			must.StrContains(t, f.reasons[0], tc.reason)
			must.StrNotContains(t, f.reasons[0], "static")
		})
	}
}

// TestFleet_StaticIsNotEligible: a person takes the node out of service, so the group buys
// its minimum.
func TestFleet_StaticIsNotEligible(t *testing.T) {
	setHooks(t, map[string]hookFunc{
		"add": staticNode("static", "a", nil),
		"out": func(_ *fleet, s *simtest.Sim) error {
			return s.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, s.Next(), s.Node("static").ID, structs.NodeSchedulingIneligible, 0, nil, false)
		},
	})
	f := runFleet(t, 1, nil, []*fleetGroup{staticGroup("a", nil)}, nil, 0,
		slices.Concat([]simtest.Event{hook("add")}, fleetTicks(20), []simtest.Event{hook("out")}, fleetTicks(20))...)
	must.Eq(t, 1, f.made)
}

// TestFleet_StaticAndTheLimits: the node counts neither for the maximum of the group nor
// for that of the pool, and it stays when the group shrinks to nothing.
func TestFleet_StaticAndTheLimits(t *testing.T) {
	setHooks(t, map[string]hookFunc{"add": staticNode("static", "a", nil)})
	scaling := &autoscaler.NodeScalingConfig{Pools: map[string]*autoscaler.NodePoolScaling{"default": {MaxNodes: 2}}}
	g := staticGroup("a", map[string]any{"max": 2.0})
	g.max = 2
	f := runFleet(t, 1, scaling, []*fleetGroup{g}, nil, 0, slices.Concat(
		[]simtest.Event{hook("add"), jobEvent(fleetJob("web", 3, 3000, 500, nil))}, fleetTicks(60),
		[]simtest.Event{stopEvent("web")}, fleetTicks(4*hour))...)
	t.Logf("%s", f.scales())
	must.Eq(t, 2, f.made)
	must.Eq(t, 0, f.scale("a"))
	must.True(t, f.sim.Node("static").Ready())
}

// TestFleet_StaticAndPeriodicWork: the work has no room beside the system job on a node of
// the group, which only the first one tells. It goes again, and jobs of other names that
// ask for the same do not buy the next one.
func TestFleet_StaticAndPeriodicWork(t *testing.T) {
	setHooks(t, map[string]hookFunc{"add": staticNode("static", "a", func(n *simtest.NodeSpec) { n.CPU = 500 })})
	events := []simtest.Event{hook("add")}
	for i := range 24 {
		name := fmt.Sprintf("run-%d", i)
		events = slices.Concat(events, []simtest.Event{jobEvent(fleetJob(name, 1, 3000, 500, nil))}, fleetTicks(hour/2-10), []simtest.Event{stopEvent(name)}, fleetTicks(10))
	}
	f := runFleet(t, 1, nil, []*fleetGroup{staticGroup("a", nil)}, []simtest.JobSpec{agentJob()}, 0, events...)
	t.Logf("%s, made %d", f.scales(), f.made)
	must.LessEq(t, 2, f.made)
	must.Eq(t, 0, f.scale("a"))
}

// TestFleet_StaticHeadroomPercent: two nodes with work and a headroom of half of them. The
// free node that stands by is this headroom, and a node of the provider goes when it was
// there for an hour.
func TestFleet_StaticHeadroomPercent(t *testing.T) {
	var s seen
	setHooks(t, map[string]hookFunc{"add": staticNode("static", "a", nil), "look": s.hook})
	elsewhere := func(j *simtest.JobSpec) {
		j.Constraints = []simtest.ConstraintSpec{{L: "${node.unique.name}", Op: "!=", R: "static"}}
	}
	g := staticGroup("a", map[string]any{"headroom_percent": 50.0})
	f := runFleet(t, 1, nil, []*fleetGroup{g}, []simtest.JobSpec{fleetJob("web", 2, 3900, 500, elsewhere)}, 60, slices.Concat(
		[]simtest.Event{hook("look"), hook("add")}, fleetTicks(hour), []simtest.Event{hook("look")}, fleetTicks(hour), []simtest.Event{hook("look")})...)
	t.Logf("%s", f.scales())
	must.SliceEmpty(t, f.waiting)
	must.Eq(t, []int{4, 4, 2}, s.scale)
}

// TestFleet_StaticFirstNodeIsRefused: the provider makes no machine for the group that was
// asked for the first node, so the other one gets the work.
func TestFleet_StaticFirstNodeIsRefused(t *testing.T) {
	setHooks(t, map[string]hookFunc{"add": staticNode("static", "a,b", func(n *simtest.NodeSpec) { n.CPU = 500 })})
	a, b := staticGroup("a", nil), staticGroup("b", nil)
	a.noCapacity = true
	f := runFleet(t, 1, nil, []*fleetGroup{a, b}, []simtest.JobSpec{fleetJob("web", 3, 3000, 500, nil)}, 0, append([]simtest.Event{hook("add")}, fleetTicks(60)...)...)
	t.Logf("%s, reasons %q", f.scales(), f.reasons)
	must.SliceEmpty(t, f.waiting)
	must.Eq(t, 3, f.scale("b"))
}
