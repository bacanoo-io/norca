// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"slices"
	"testing"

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
