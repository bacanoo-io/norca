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

// newTemplate is the hook that gives the nodes of group a another image.
func newTemplate(f *fleet, s *simtest.Sim) error {
	old, err := f.object("a")
	if err != nil {
		return err
	}
	obj := old.Copy()
	obj.Spec["node"] = map[string]any{"parameters": map[string]any{"image": "next"}}
	return s.State.UpsertCustomObject(structs.MsgTypeTestSetup, s.Next(), obj, old.ModifyIndex)
}

// TestFleet_BrokenOwnNodes: a static node stands by for the group, the nodes of the provider
// are broken, and new work comes each half hour. The group gets one node a day, whatever the
// work asks for and with new leaders, and one more for a new template.
func TestFleet_BrokenOwnNodes(t *testing.T) {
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
			setHooks(t, map[string]hookFunc{"add": staticNode("static", "a", small), "leader": newLeader, "template": newTemplate})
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

// TestFleet_SickNodeRunsTheWork: a static node stands by for the group, and something of the
// own node is not healthy that its work does not need. The group grows for more of that work,
// also with a new leader.
func TestFleet_SickNodeRunsTheWork(t *testing.T) {
	for name, sicken := range map[string]func(*structs.Node){
		"a driver": func(n *structs.Node) { n.Drivers["other"] = &structs.DriverInfo{Detected: true} },
		"a device": func(n *structs.Node) {
			n.NodeResources.Devices = []*structs.NodeDeviceResource{{Vendor: "nvidia", Type: "gpu", Name: "t4",
				Instances: []*structs.NodeDevice{{ID: "1", Healthy: false}}}}
		},
		"a CSI plugin": func(n *structs.Node) {
			n.CSINodePlugins = map[string]*structs.CSIInfo{"disks": {PluginID: "disks", NodeInfo: &structs.CSINodeInfo{}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			setHooks(t, map[string]hookFunc{
				"add":    staticNode("static", "a", func(n *simtest.NodeSpec) { n.CPU, n.Cores = 1000, 1 }),
				"sicken": changeStatic("a-1", sicken), "leader": newLeader,
			})
			g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: 1, min: 1, max: 20, spec: mergeMin(nil)}
			f := runFleet(t, 1, nil, []*fleetGroup{g}, nil, 2, slices.Concat([]simtest.Event{hook("sicken"), hook("add")}, fleetTicks(10),
				[]simtest.Event{jobEvent(fleetJob("web", 3, 3000, 500, nil))}, fleetTicks(3*hour),
				[]simtest.Event{hook("leader"), jobEvent(fleetJob("more", 2, 3000, 500, nil))}, fleetTicks(3*hour))...)
			t.Logf("%d nodes made, scales %s", f.made, f.scales())
			must.SliceEmpty(t, f.waiting)
			must.Eq(t, 5, f.made)
		})
	}
}

// TestFleet_NewImageIsBroken: the own node ran the work of a group for which a static node
// stands by. With a new template the machines are broken: one node a day is made, while the
// old one is there and when it is gone, also with a new leader.
func TestFleet_NewImageIsBroken(t *testing.T) {
	for _, isGone := range []bool{false, true} {
		t.Run(fmt.Sprintf("the old node is gone %t", isGone), func(t *testing.T) {
			g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: 1, max: 20, spec: standbySpec(mergeMin(nil))}
			setHooks(t, map[string]hookFunc{
				"add":    staticNode("static", "a", func(n *simtest.NodeSpec) { n.CPU, n.Cores = 1000, 1 }),
				"leader": newLeader, "sicken": changeStatic("a-1", func(n *structs.Node) { n.Drivers["other"] = &structs.DriverInfo{Detected: true} }),
				"template": func(f *fleet, s *simtest.Sim) error { g.broken = true; return newTemplate(f, s) },
				"gone": func(f *fleet, s *simtest.Sim) error {
					f.nodes["a"] = slices.DeleteFunc(f.nodes["a"], func(name string) bool { return name == "a-1" })
					return s.State.DeleteNode(structs.NodeDeregisterRequestType, s.Next(), []string{s.Node("a-1").ID})
				},
			})
			events := slices.Concat([]simtest.Event{hook("add"), jobEvent(fleetJob("web", 1, 3000, 500, nil))}, fleetTicks(hour),
				[]simtest.Event{hook("sicken"), hook("template")}, fleetTicks(10), []simtest.Event{stopEvent("web")}, fleetTicks(2))
			if isGone {
				events = append(events, hook("gone"))
			}
			for i := range 40 {
				name := fmt.Sprintf("run-%d", i)
				events = slices.Concat(events, []simtest.Event{jobEvent(fleetJob(name, 2, 2500, 500, nil))}, fleetTicks(hour/2-10),
					[]simtest.Event{stopEvent(name)}, fleetTicks(10))
				if i%12 == 6 {
					events = append(events, hook("leader"))
				}
			}
			f := runFleet(t, 1, nil, []*fleetGroup{g}, nil, 0, events...)
			t.Logf("%d nodes made, scales %s", f.made, f.scales())
			must.Eq(t, 2, f.made) // the first one, and one of the new template
		})
	}
}

// TestFleet_SlowNodes: machines take 50 minutes to join, so they no longer count as joining.
// The work and the headroom that got them ask for no others.
func TestFleet_SlowNodes(t *testing.T) {
	for _, tc := range []struct {
		headroom float64
		want     int
	}{{0, 5}, {2, 7}} {
		t.Run(fmt.Sprintf("a headroom of %.0f", tc.headroom), func(t *testing.T) {
			setHooks(t, map[string]hookFunc{"leader": newLeader})
			g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: 1, min: 1, max: 20, join: 100,
				spec: mergeMin(map[string]any{"headroom_nodes": tc.headroom})}
			f := runFleet(t, 1, nil, []*fleetGroup{g}, nil, 2, slices.Concat(
				[]simtest.Event{jobEvent(fleetJob("web", 5, 3000, 500, nil))}, fleetTicks(30), []simtest.Event{hook("leader")}, fleetTicks(3*hour))...)
			t.Logf("%d nodes made, scales %s", f.made, f.scales())
			must.SliceEmpty(t, f.waiting)
			must.Eq(t, tc.want, f.made)
		})
	}
}
