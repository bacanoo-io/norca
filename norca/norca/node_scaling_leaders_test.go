// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/shoenig/test/must"
)

// eachLeader puts a new leader before each so many ticks, 0 for never.
func eachLeader(ticks, each int) []simtest.Event {
	var out []simtest.Event
	for i := range ticks {
		if each > 0 && i%each == 0 {
			out = append(out, hook("leader"))
		}
		out = append(out, fleetTicks(1)...)
	}
	return out
}

// lowest returns the first tick from which on the scale of the group is n for good, -1 for never.
func (f *fleet) lowest(group string, n int64) int {
	scales := f.history[group]
	at := len(scales)
	for at > 0 && scales[at-1] == n {
		at--
	}
	if at == len(scales) {
		return -1
	}
	return at
}

// TestFleet_LeadersAndWaits: what a group waits for comes, about as late as with one leader,
// also when a new one leads each hour or each 5 minutes: nodes that the work does not need any
// more go, one after 10 minutes, and the own node goes an hour after another one stands by.
func TestFleet_LeadersAndWaits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		group  func() *fleetGroup
		jobs   []simtest.JobSpec
		before []simtest.Event
		scale  int64
	}{
		{name: "the work is gone", scale: 1, jobs: []simtest.JobSpec{fleetJob("web", 5, 3000, 500, nil)},
			group:  func() *fleetGroup { return downGroup("a", 5, 20, scaleDownSpec()) },
			before: slices.Concat(fleetTicks(hour), []simtest.Event{stopEvent("web")})},
		{name: "a node stands by", scale: 0, before: slices.Concat(fleetTicks(hour), []simtest.Event{hook("add")}),
			group: func() *fleetGroup {
				g := staticGroup("a", nil)
				g.start = 1
				return g
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			took := map[int]int{}
			for _, each := range []int{0, hour, 10} {
				setHooks(t, map[string]hookFunc{"leader": newLeader, "add": staticNode("static", "a", nil)})
				f := runFleet(t, 1, nil, []*fleetGroup{tc.group()}, tc.jobs, 0, slices.Concat(tc.before, eachLeader(5*hour, each))...)
				at := f.lowest("a", tc.scale)
				t.Logf("a new leader each %d ticks: %s", each, f.scales())
				must.Positive(t, at, must.Sprintf("each %d", each))
				took[each] = at - hour
			}
			t.Logf("ticks after the change: %v", took)
			must.LessEq(t, took[0]+10, took[hour])
			must.LessEq(t, took[0]+10, took[10])
		})
	}
}

// loseDatacenter is the hook that stops the leader and all nodes of the groups at the same time.
// The next leader takes these nodes for ready until their time is over (nodesOf).
func loseDatacenter(groups ...string) hookFunc {
	return func(f *fleet, s *simtest.Sim) error {
		f.stop()
		f.unheard = map[string]bool{}
		for _, group := range groups {
			for _, name := range f.nodes[group] {
				if n := s.Node(name); n != nil {
					f.unheard[n.ID] = true
				}
			}
		}
		return newLeader(f, s)
	}
}

// TestFleet_DatacenterGoesWithTheLeader: the datacenter dc2 is lost with the leader, just before
// or after a node of dc1 is to go whose work has a place only in dc2. The nodes of dc2 look ready
// for 5 minutes. No node goes in that time, and none after it, as then there is no place. When
// only the leader is lost, or a node of dc1 has room, the group is lowered as ever.
func TestFleet_DatacenterGoesWithTheLeader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		isLost bool // the datacenter
		spread bool // each allocation of the job has a node of its own
		want   int64
	}{
		{name: "the work has a place in the lost one only", isLost: true, spread: true, want: 2},
		{name: "there is a place in the other one", isLost: true, want: 1},
		{name: "only the leader is lost", spread: true, want: 1},
	} {
		for _, before := range []int{1, 10, 18, 19, 20, 21} { // looks after the group has a node too many
			t.Run(fmt.Sprintf("%s, after %d looks", tc.name, before), func(t *testing.T) {
				hooks := map[string]hookFunc{"lose": loseDatacenter(), "down": loseDatacenter(), "extra": func(*fleet, *simtest.Sim) error { return nil }}
				if tc.isLost {
					hooks["lose"], hooks["down"] = loseDatacenter("b"), nodesOf(structs.NodeStatusDown, "b")
				}
				setHooks(t, hooks)
				a, b := downGroup("a", 2, 2, scaleDownSpec()), downGroup("b", 2, 2, nil)
				b.node, b.min = fleetNode("dc2"), 2
				web := fleetJob("web", 2, 400, 400, func(j *simtest.JobSpec) {
					j.DCs = []string{"dc1", "dc2"}
					j.Affinities = []simtest.AffinitySpec{{L: "${node.datacenter}", R: "dc1", Op: "=", Weight: 100}}
					if tc.spread {
						j.Constraints = []simtest.ConstraintSpec{{Op: structs.ConstraintDistinctHosts, R: "true"}}
					}
				})
				f := runFleet(t, 1, nil, []*fleetGroup{a, b}, []simtest.JobSpec{web}, 0, slices.Concat(fleetTicks(before),
					[]simtest.Event{hook("lose")}, fleetTicks(10), []simtest.Event{hook("down")}, fleetTicks(hour))...)
				t.Log(f.scales())
				must.Eq(t, tc.want, int64(f.scale("a")))
				if tc.want == 2 && before <= 20 {
					must.Eq(t, "a: 2@1, b: 2@1", f.scales())
				}
			})
		}
	}
}
