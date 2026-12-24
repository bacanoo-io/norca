// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"maps"
	"testing"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/shoenig/test/must"
)

// The nodes that stand ready beside the work: the headroom of a node group in nodes.

// standbySpec is a group that is lowered when it can be, with the further fields.
func standbySpec(fields map[string]any) map[string]any {
	spec := scaleDownSpec()
	spec["policy"].(map[string]any)["cooldown"] = "1m"
	maps.Copy(spec, fields)
	return spec
}

// emptyNodes returns how many sound nodes of the group are ready and have no work.
func (f *fleet) emptyNodes(group string) int {
	busy := map[string]bool{}
	for _, a := range f.sim.Cluster().Allocs {
		if !a.TerminalStatus() && a.Job.Type != structs.JobTypeSystem {
			busy[a.NodeID] = true
		}
	}
	n := 0
	for _, name := range f.nodes[group] {
		node := f.sim.Node(name)
		if node != nil && node.Ready() && node.Drivers["exec"].Healthy && !busy[node.ID] {
			n++
		}
	}
	return n
}

// seen notes the empty nodes and the scale of the group a at the hook "look".
type seen struct{ empty, scale []int }

func (s *seen) hook(f *fleet, _ *simtest.Sim) error {
	s.empty, s.scale = append(s.empty, f.emptyNodes("a")), append(s.scale, f.scale("a"))
	return nil
}

func jobEvent(job simtest.JobSpec) simtest.Event {
	return simtest.Event{Kind: simtest.JobRegister, Job: &job}
}

func stopEvent(name string) simtest.Event {
	return simtest.Event{Kind: simtest.JobStop, Name: name, Job: &simtest.JobSpec{Name: name}}
}

// TestFleet_StandbyBesideWork: two whole nodes stand ready beside nodes that are used to 75
// and to 25 percent, whose free parts add up to more than two nodes. A system job on each
// node takes nothing of that. Work that takes one brings the next, and when it is gone the
// one too many goes, also beside busy nodes.
func TestFleet_StandbyBesideWork(t *testing.T) {
	light := agentJob()
	light.Groups[0].Tasks[0].CPU = 300
	for _, cpu := range []int{3000, 1000} {
		t.Run(fmt.Sprintf("%d of 4000 MHz", cpu), func(t *testing.T) {
			var s seen
			setHooks(t, map[string]func(*fleet, *simtest.Sim) error{"look": s.hook})
			own := func(j *simtest.JobSpec) { j.Constraints = []simtest.ConstraintSpec{{Op: "distinct_hosts"}} }
			g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: 1, max: 30, spec: standbySpec(map[string]any{"headroom_nodes": float64(2)})}
			events := append(fleetTicks(80), hook("look"), jobEvent(fleetJob("more", 1, 3500, 500, nil)))
			events = append(append(events, fleetTicks(80)...), hook("look"), stopEvent("more"))
			events = append(append(events, fleetTicks(120)...), hook("look"))
			f := runFleet(t, 1, nil, []*fleetGroup{g}, []simtest.JobSpec{light, fleetJob("web", 6, cpu, 500, own)}, 20, events...)
			t.Logf("empty %v, scale %v, scales %s", s.empty, s.scale, f.scales())
			must.Eq(t, []int{2, 2, 2}, s.empty)
			must.Eq(t, []int{8, 9, 8}, s.scale)
			must.SliceEmpty(t, f.waiting)
			raised, lowered := f.moves("a")
			must.LessEq(t, 5, raised+lowered, must.Sprint("bought and removed in turns"))
		})
	}
}

// TestFleet_StandbyAtTheMaximum: the standby is filled up to the maximum of the group.
func TestFleet_StandbyAtTheMaximum(t *testing.T) {
	g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: 1, max: 5, spec: standbySpec(map[string]any{"headroom_nodes": float64(2)})}
	f := runFleet(t, 1, nil, []*fleetGroup{g}, []simtest.JobSpec{fleetJob("web", 4, 3000, 500, nil)}, 60)
	must.Eq(t, 5, f.scale("a"))
	must.SliceEmpty(t, f.waiting)
	must.Len(t, 1, f.empty)
}

// TestFleet_StandbyWindow: a window changes the standby at its start and at its end, up and
// down, beside nodes that are full.
func TestFleet_StandbyWindow(t *testing.T) {
	// The clock of the simulation starts at midnight UTC; an hour has 120 ticks.
	for _, tc := range []struct {
		name            string
		always, window  any
		before, in, end int
	}{
		{"more in the window", float64(0), float64(3), 0, 3, 0},
		{"left out for the group", nil, float64(2), 0, 2, 0},
		{"fewer in the window", float64(3), float64(1), 3, 1, 3},
		{"none in the window", float64(2), float64(0), 2, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s seen
			setHooks(t, map[string]func(*fleet, *simtest.Sim) error{"look": s.hook})
			spec := standbySpec(map[string]any{"schedule": map[string]any{"w": map[string]any{
				"start": "0 2 * * *", "duration": "2h", "headroom_nodes": tc.window}}})
			if tc.always != nil {
				spec["headroom_nodes"] = tc.always
			}
			g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: 1, max: 30, spec: spec}
			events := append([]simtest.Event{hook("look")}, fleetTicks(2*hour)...)
			events = append(append(events, hook("look")), fleetTicks(2*hour)...)
			events = append(events, hook("look"))
			f := runFleet(t, 1, nil, []*fleetGroup{g}, []simtest.JobSpec{fleetJob("web", 5, 3500, 500, nil)}, 2*hour-10, events...)
			t.Logf("empty %v, scales %s", s.empty, f.scales())
			must.Eq(t, []int{tc.before, tc.in, tc.end}, s.empty)
		})
	}
}

// TestFleet_StandbyIsBroken: the driver of the nodes that stand ready breaks, or they go
// down. They are not ready standby, so two others are bought. When these break too, no
// more are: the group has a maximum of 30.
func TestFleet_StandbyIsBroken(t *testing.T) {
	for _, isDown := range []bool{false, true} {
		for _, isAll := range []bool{false, true} {
			t.Run(fmt.Sprintf("down %t, the new ones too %t", isDown, isAll), func(t *testing.T) {
				hurt := func(f *fleet, s *simtest.Sim) error {
					busy := map[string]bool{}
					for _, a := range s.Cluster().Allocs {
						if !a.TerminalStatus() {
							busy[a.NodeID] = true
						}
					}
					for _, name := range f.nodes["a"] {
						node := s.Node(name)
						if busy[node.ID] || !node.Ready() {
							continue
						}
						node = node.Copy()
						if isDown {
							node.Status = structs.NodeStatusDown
						}
						for _, driver := range node.Drivers {
							driver.Healthy = false
						}
						if err := s.State.UpsertNode(structs.NodeRegisterRequestType, s.Next(), node); err != nil {
							return err
						}
					}
					return nil
				}
				var s seen
				setHooks(t, map[string]func(*fleet, *simtest.Sim) error{"look": s.hook, "hurt": hurt})
				g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: 1, max: 30, spec: standbySpec(map[string]any{"headroom_nodes": float64(2)})}
				events := []simtest.Event{hook("look"), hook("hurt")}
				for range 48 {
					events = append(events, fleetTicks(10)...)
					if isAll {
						events = append(events, hook("hurt"))
					}
				}
				f := runFleet(t, 1, nil, []*fleetGroup{g}, []simtest.JobSpec{fleetJob("web", 1, 3000, 500, nil)}, 60, append(events, hook("look"))...)
				t.Logf("empty %v, scales %s, reasons %q", s.empty, f.scales(), f.reasons)
				must.Eq(t, 2, s.empty[0])
				must.Eq(t, 5, f.scale("a"))
				if isAll {
					must.StrContains(t, fmt.Sprint(f.reasons), "no more nodes are bought for the headroom")
				} else {
					must.Eq(t, 2, s.empty[1])
				}
			})
		}
	}
}
