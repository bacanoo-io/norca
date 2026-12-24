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

// Node groups of which no node is ready.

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
