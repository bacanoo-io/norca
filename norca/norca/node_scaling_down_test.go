// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/shoenig/test/must"
)

// Node groups of which no node is ready, or whose own nodes are of no use.

// nodesOf is the hook that sets the nodes of the groups, those there are at that moment,
// down or ready.
func nodesOf(status string, groups ...string) hookFunc {
	return func(f *fleet, s *simtest.Sim) error {
		for _, group := range groups {
			for _, name := range f.nodes[group] {
				n := s.Node(name)
				if n == nil || n.Status == status {
					continue
				}
				if err := s.State.UpdateNodeStatus(structs.NodeUpdateStatusRequestType, s.Next(), n.ID, status, time.Now().Unix(), nil); err != nil {
					return err
				}
				s.NodeEvals(s.Node(name))
			}
		}
		return nil
	}
}

func downGroup(name string, start, most int, spec map[string]any) *fleetGroup {
	return &fleetGroup{name: name, node: fleetNode("dc1"), start: start, min: 1, max: most, spec: spec}
}

// TestFleet_NoNodeIsReady: the nodes of the only group are down, each two hours for a while or
// for good, and work waits. The scale stays: their operator replaces those that stay down.
func TestFleet_NoNodeIsReady(t *testing.T) {
	setHooks(t, map[string]hookFunc{
		"down":   nodesOf(structs.NodeStatusDown, "a"),
		"up":     nodesOf(structs.NodeStatusReady, "a"),
		"leader": newLeader,
	})
	for _, spec := range []map[string]any{nil, scaleDownSpec()} {
		for _, ticks := range []int{6, 20, hour} {
			t.Run(fmt.Sprintf("down for %d ticks, scale down %t", ticks, spec != nil), func(t *testing.T) {
				var events []simtest.Event
				for range 24 {
					events = slices.Concat(events, []simtest.Event{hook("down")}, fleetTicks(ticks/2), []simtest.Event{hook("leader")},
						fleetTicks(ticks-ticks/2), []simtest.Event{hook("up")}, fleetTicks(2*hour-ticks))
				}
				f := runFleet(t, 1, nil, []*fleetGroup{downGroup("a", 3, 40, spec)}, []simtest.JobSpec{fleetJob("web", 3, 2100, 500, nil)}, 5, events...)
				must.Eq(t, "a: 3@1", f.scales())
				must.Eq(t, 3, f.made)
				must.SliceEmpty(t, f.waiting)
			})
		}

		f := runFleet(t, 1, nil, []*fleetGroup{downGroup("a", 3, 40, spec)}, nil, 5,
			slices.Concat([]simtest.Event{hook("down"), jobEvent(fleetJob("web", 3, 3000, 500, nil))}, fleetTicks(6*hour))...)
		must.Eq(t, "a: 3@1", f.scales())
		must.SliceNotEmpty(t, f.waiting)
		must.StrContains(t, strings.Join(f.reasons, " "), "replaced by the repair of the group")
	}
}

// TestFleet_BrokenOwnNodes: a static node stands by for the group, the nodes of the provider
// are broken, and new work comes each half hour. The group gets one node a day, whatever the
// work asks for and with new leaders, and one more for a new template.
func TestFleet_BrokenOwnNodes(t *testing.T) {
	template := func(f *fleet, s *simtest.Sim) error {
		old, err := f.object("a")
		if err != nil {
			return err
		}
		obj := old.Copy()
		obj.Spec["node"] = map[string]any{"parameters": map[string]any{"image": "next"}}
		return s.State.UpsertCustomObject(structs.MsgTypeTestSetup, s.Next(), obj, old.ModifyIndex)
	}
	small := func(n *simtest.NodeSpec) { n.CPU, n.Cores = 1000, 1 }
	for _, tc := range []struct {
		name     string
		job      func(name string) simtest.JobSpec
		lasting  bool
		template bool
		headroom int
		days     int
		want     int
	}{
		{name: "a device", days: 1, want: 1, job: func(name string) simtest.JobSpec { return fleetJob(name, 2, 500, 500, askGPU(1)) }},
		{name: "ordinary work", days: 1, want: 1, job: func(name string) simtest.JobSpec { return fleetJob(name, 2, 2500, 500, nil) }},
		{name: "the jobs stay", days: 1, want: 1, lasting: true, job: func(name string) simtest.JobSpec { return fleetJob(name, 2, 2500, 500, nil) }},
		{name: "a headroom", days: 1, want: 4, headroom: 2, job: func(name string) simtest.JobSpec { return fleetJob(name, 2, 2500, 500, nil) }},
		{name: "two days", days: 2, want: 2, job: func(name string) simtest.JobSpec { return fleetJob(name, 2, 2500, 500, nil) }},
		{name: "a new template", days: 1, want: 2, template: true, job: func(name string) simtest.JobSpec { return fleetJob(name, 2, 2500, 500, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHooks(t, map[string]hookFunc{"add": staticNode("static", "a", small), "leader": newLeader, "template": template})
			events := []simtest.Event{hook("add")}
			for i := range 48 * tc.days {
				name := fmt.Sprintf("run-%d", i)
				events = slices.Concat(events, []simtest.Event{jobEvent(tc.job(name))}, fleetTicks(hour/2-10))
				if !tc.lasting {
					events = append(events, stopEvent(name))
				}
				events = append(events, fleetTicks(10)...)
				if i%12 == 6 {
					events = append(events, hook("leader"))
				}
				if i == 20 && tc.template {
					events = append(events, hook("template"))
				}
			}
			g := staticGroup("a", nil)
			g.broken = true
			if tc.headroom > 0 {
				g.spec["headroom_nodes"] = float64(tc.headroom)
			}
			f := runFleet(t, 1, nil, []*fleetGroup{g}, nil, 0, events...)
			t.Logf("%d nodes made, scales %s", f.made, f.scales())
			must.Eq(t, tc.want, f.made)
			must.StrContains(t, strings.Join(f.reasons, " "), "its last own node was broken or did not join")
		})
	}
}
