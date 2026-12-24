// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/shoenig/test/must"
)

// agentJob is a system job that takes 1200 of the 4000 MHz of each node.
func agentJob() simtest.JobSpec {
	return fleetJob("agent", 1, 1200, 100, func(j *simtest.JobSpec) { j.Type = structs.JobTypeSystem })
}

// TestFleet_FirstNodeTells: work fits only without the system job. The one node of each
// group tells it, and no other is made.
func TestFleet_FirstNodeTells(t *testing.T) {
	for _, n := range []int{1, 20} {
		var groups []*fleetGroup
		for i := range n {
			groups = append(groups, &fleetGroup{name: fmt.Sprintf("a%02d", i), node: fleetNode("dc1"), max: 30, spec: scaleDownSpec()})
		}
		f := runFleet(t, 1, nil, groups, []simtest.JobSpec{agentJob(), fleetJob("web", 4, 3000, 500, nil)}, 960)
		left := 0
		for _, g := range groups {
			left += f.scale(g.name)
		}
		t.Logf("%d groups: %d nodes made, %d left after 8 hours", n, f.made, left)
		must.Eq(t, n, f.made)
		must.Eq(t, n, left)
	}
}

// TestFleet_TrialForEachNewJob: a batch job with a new name each half hour that does not
// fit beside the system job. The node that stands there tells it for each.
func TestFleet_TrialForEachNewJob(t *testing.T) {
	var after []simtest.Event
	name := func(i int) string { return fmt.Sprintf("run-%d", i) }
	for i := range 16 {
		job := fleetJob(name(i), 1, 3000, 500, func(j *simtest.JobSpec) { j.Type = structs.JobTypeBatch })
		if i > 0 {
			after = append(after, simtest.Event{Kind: simtest.JobStop, Name: name(i - 1), Job: &simtest.JobSpec{Name: name(i - 1)}})
		}
		after = append(append(after, simtest.Event{Kind: simtest.JobRegister, Job: &job}), fleetTicks(60)...)
	}
	f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), max: 30, spec: scaleDownSpec()}}, []simtest.JobSpec{agentJob()}, 5, after...)
	t.Logf("%d nodes made, scales %s", f.made, f.scales())
	must.Eq(t, 1, f.made)
	must.Eq(t, 1, f.scale("a"))
}

// TestFleet_WhatTheNodeShows: the node of the group shows that work has no room beside the
// system job. What changes that brings the nodes at once. Nothing else brings any.
func TestFleet_WhatTheNodeShows(t *testing.T) {
	other := fleetJob("other", 4, 3000, 500, nil)
	next := func(cpu int) *simtest.JobSpec {
		job := agentJob()
		job.Rev, job.Groups[0].Tasks[0].CPU = 1, cpu
		return &job
	}
	setHooks(t, map[string]func(*fleet, *simtest.Sim) error{
		"leader": newLeader,
		"template": func(f *fleet, s *simtest.Sim) error {
			old, err := f.object("a")
			if err != nil {
				return err
			}
			obj := old.Copy()
			obj.Spec["node"] = map[string]any{"parameters": map[string]any{"image": "next"}}
			return s.State.UpsertCustomObject(structs.MsgTypeTestSetup, s.Next(), obj, old.ModifyIndex)
		},
	})
	for _, tc := range []struct {
		name        string
		change      []simtest.Event
		made, scale int
	}{
		{"nothing", nil, 1, 1},
		{"a new leader", []simtest.Event{hook("leader")}, 1, 1},
		{"another job", []simtest.Event{{Kind: simtest.JobRegister, Job: &other}}, 1, 1},
		{"another job with a new leader", []simtest.Event{hook("leader"), {Kind: simtest.JobRegister, Job: &other}}, 1, 1},
		{"a new template", []simtest.Event{hook("template")}, 1, 1},
		{"a new template with a new leader", []simtest.Event{hook("template"), hook("leader")}, 1, 1},
		{"the same size of the system job", []simtest.Event{{Kind: simtest.JobRegister, Job: next(1200)}}, 1, 1},
		{"a smaller system job", []simtest.Event{{Kind: simtest.JobRegister, Job: next(500)}}, 5, 5},
		{"no system job", []simtest.Event{{Kind: simtest.JobStop, Name: "agent", Job: &simtest.JobSpec{Name: "agent"}}}, 5, 5},
		{"no system job with a new leader", []simtest.Event{
			{Kind: simtest.JobStop, Name: "agent", Job: &simtest.JobSpec{Name: "agent"}}, hook("leader"),
		}, 5, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), max: 30, spec: scaleDownSpec()}},
				[]simtest.JobSpec{agentJob(), fleetJob("web", 4, 3000, 500, nil)}, 80, append(tc.change, fleetTicks(100)...)...)
			t.Logf("%d nodes made, scales %s", f.made, f.scales())
			must.Eq(t, tc.made, f.made)
			must.Eq(t, tc.scale, f.scale("a"))
		})
	}
}

// TestFleet_JobsShareTheTrial: 5 jobs that do not fit beside the system job come at once.
// One node tells it for all of them.
func TestFleet_JobsShareTheTrial(t *testing.T) {
	jobs := []simtest.JobSpec{agentJob()}
	for i := range 5 {
		jobs = append(jobs, fleetJob(fmt.Sprintf("web-%d", i), 1, 3000, 500, nil))
	}
	f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), max: 30, spec: scaleDownSpec()}}, jobs, 100)
	must.Eq(t, 1, f.made)
	must.Eq(t, 1, f.scale("a"))
}

// TestFleet_SystemJobAlone: a group with nothing but a system job goes to its one node.
func TestFleet_SystemJobAlone(t *testing.T) {
	light := agentJob()
	light.Groups[0].Tasks[0].CPU = 100
	for _, tc := range []struct {
		start int
		agent simtest.JobSpec
	}{{1, light}, {5, light}, {2, agentJob()}} {
		g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: tc.start, max: 30, spec: scaleDownSpec()}
		f := runFleet(t, 1, nil, []*fleetGroup{g}, []simtest.JobSpec{tc.agent}, 480)
		if f.scale("a") != 1 {
			t.Errorf("from %d nodes: %s", tc.start, f.scales())
		}
	}
}

// TestFleet_WorkOfManySizes: 5 jobs of other sizes that do not fit beside the system job, at
// once and one each half hour. The node that stands there tells it for each.
func TestFleet_WorkOfManySizes(t *testing.T) {
	sizes := []int{3300, 2900, 3500, 3100, 3700}
	var atOnce []simtest.JobSpec
	var later []simtest.Event
	for i, cpu := range sizes {
		job := fleetJob(fmt.Sprintf("web-%d", i), 1, cpu, 500, nil)
		atOnce = append(atOnce, job)
		later = append(append(later, simtest.Event{Kind: simtest.JobRegister, Job: &job}), fleetTicks(60)...)
	}
	for name, tc := range map[string]struct {
		jobs  []simtest.JobSpec
		ticks int
		after []simtest.Event
	}{
		"at once": {atOnce, 960, nil},
		"later":   {nil, 5, append(later, fleetTicks(660)...)},
	} {
		f := runFleet(t, 1, nil, oneGroup(scaleDownSpec()), append([]simtest.JobSpec{agentJob()}, tc.jobs...), tc.ticks, tc.after...)
		t.Logf("%s: %d nodes made, scales %s", name, f.made, f.scales())
		must.Eq(t, 1, f.made, must.Sprint(name))
		must.Eq(t, 1, f.scale("a"), must.Sprint(name))
	}
}

// TestFleet_SystemJobChangesOften: a new version of the system job each 10 minutes for 8
// hours. The work that has no room beside it gets no node.
func TestFleet_SystemJobChangesOften(t *testing.T) {
	var after []simtest.Event
	for i := range 48 {
		agent := agentJob()
		agent.Rev = i + 1
		after = append(append(after, simtest.Event{Kind: simtest.JobRegister, Job: &agent}), fleetTicks(20)...)
	}
	f := runFleet(t, 1, nil, oneGroup(scaleDownSpec()), []simtest.JobSpec{agentJob(), fleetJob("web", 4, 3000, 500, nil)}, 5, after...)
	t.Logf("%d nodes made, scales %s", f.made, f.scales())
	must.Eq(t, 1, f.made)
}

// hour is an hour of a fleet in ticks.
const hour = 120

// TestFleet_NewMachinesDiffer: the machines that a group makes now do not take the work that
// its older node takes: their driver is unhealthy, or they are of another sort that the
// constraint of the job leaves out, under the same template. A job of 4 has one allocation on
// the old node and 3 that wait. That one fails every 2 minutes and is placed on the old node
// again, after a constant delay or after those of the default policy. This says nothing of the
// machines that are made now, so it must not buy nodes for the 3 again each time.
func TestFleet_NewMachinesDiffer(t *testing.T) {
	const hours = 4
	setHooks(t, map[string]func(*fleet, *simtest.Sim) error{
		"broken": func(f *fleet, _ *simtest.Sim) error {
			f.groups[0].broken = true
			return nil
		},
		"other sort": func(f *fleet, _ *simtest.Sim) error {
			f.groups[0].node.Attr = map[string]string{"cpu.sort": "new"}
			return nil
		},
	})
	for _, machines := range []string{"broken", "other sort"} {
		for _, churn := range []string{"", "constant delay", "default delay"} {
			for _, isLowered := range []bool{false, true} {
				// The old node and 3 for those that wait. A sound node that did not help is tried
				// again once in an hour. With the default delay, which grows to an hour, nothing is
				// blocked for more than forgetAfter at times: the work counts as new after that.
				most := 1 + 3
				switch {
				case churn == "default delay":
					most += 2 * hours
				case machines == "other sort":
					most += hours
				}
				t.Run(fmt.Sprintf("%s, %q, scale down %t", machines, churn, isLowered), func(t *testing.T) {
					web := fleetJob("web", 4, 3000, 500, func(j *simtest.JobSpec) {
						if churn == "constant delay" {
							j.Groups[0].Reschedule = &simtest.RescheduleSpec{Delay: 30 * time.Second, Function: "constant"}
						}
						if machines == "other sort" {
							j.Constraints = []simtest.ConstraintSpec{{L: "${attr.cpu.sort}", Op: "=", R: "old"}}
						}
					})
					events := []simtest.Event{hook(machines), {Kind: simtest.JobRegister, Job: &web}}
					for range hours * hour / 4 {
						events = append(events, fleetTicks(4)...)
						if churn != "" {
							events = append(events, simtest.Event{Kind: simtest.AllocFail, Share: 100})
						}
					}
					g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: 1, max: 30}
					g.node.Attr = map[string]string{"cpu.sort": "old"}
					if isLowered {
						g.spec = scaleDownSpec()
					}
					f := runFleet(t, 1, nil, []*fleetGroup{g}, nil, 2, events...)
					t.Logf("%d nodes made, scales %s", f.made, f.scales())
					must.LessEq(t, most, f.made)
				})
			}
		}
	}
}

// TestFleet_NodesUsableLate: a node can run the work only 4 minutes after it is ready, as with
// a plugin that starts late. It counts as one that did not take the work by then, but it takes
// it later. The next work of the same kind must get all its nodes at once.
func TestFleet_NodesUsableLate(t *testing.T) {
	const late = 8 // ticks
	for _, isUnsound := range []bool{false, true} {
		for _, isSameJob := range []bool{false, true} {
			t.Run(fmt.Sprintf("driver unhealthy %t, same job %t", isUnsound, isSameJob), func(t *testing.T) {
				first := map[string]int{} // the tick at which a node was first seen
				setHooks(t, map[string]func(*fleet, *simtest.Sim) error{
					"late": func(f *fleet, _ *simtest.Sim) error {
						f.groups[0].broken = isUnsound
						if !isUnsound {
							f.groups[0].node.Attr = nil
						}
						return nil
					},
					"tick": func(f *fleet, s *simtest.Sim) error {
						nodes, err := s.State.Nodes(nil)
						if err != nil {
							return err
						}
						for raw := nodes.Next(); raw != nil; raw = nodes.Next() {
							node := raw.(*structs.Node)
							if _, ok := first[node.ID]; !ok {
								first[node.ID] = f.ticks
							}
							if f.ticks-first[node.ID] != late {
								continue
							}
							node = node.Copy()
							node.Attributes["plugin"] = "ready"
							for _, driver := range node.Drivers {
								driver.Healthy = true
							}
							if err := node.ComputeClass(); err != nil {
								return err
							}
							if err := s.State.UpsertNode(structs.NodeRegisterRequestType, s.Next(), node); err != nil {
								return err
							}
							s.NodeEvals(node)
						}
						return nil
					},
				})
				job := func(name string, count int) *simtest.JobSpec {
					spec := fleetJob(name, count, 3000, 500, func(j *simtest.JobSpec) {
						j.Constraints = []simtest.ConstraintSpec{{L: "${attr.plugin}", Op: "=", R: "ready"}}
					})
					return &spec
				}
				ticks := func(n int) (out []simtest.Event) {
					for range n {
						out = append(append(out, fleetTicks(1)...), hook("tick"))
					}
					return out
				}
				next := job("next", 6)
				if isSameJob {
					next = job("web", 10)
				}
				events := append([]simtest.Event{hook("late"), {Kind: simtest.JobRegister, Job: job("web", 4)}}, ticks(hour)...)
				events = append(append(events, simtest.Event{Kind: simtest.JobRegister, Job: next}), ticks(hour)...)
				g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: 1, max: 30}
				g.node.Attr = map[string]string{"plugin": "ready"}
				f := runFleet(t, 1, nil, []*fleetGroup{g}, nil, 2, events...)
				t.Logf("%d nodes made, scales %s", f.made, f.scales())
				must.Eq(t, 10, f.scale("a"))
			})
		}
	}
}

// TestFleet_FirstNodeFirst: a new group gets its minimum, and the nodes for the work once
// that node is ready. When its only node is down, nothing is bought for work until it is
// back.
func TestFleet_FirstNodeFirst(t *testing.T) {
	f := runFleet(t, 1, nil, oneGroup(nil), []simtest.JobSpec{fleetJob("web", 5, 3000, 500, nil)}, 20)
	must.Eq(t, "a: 1@1 5@5", f.scales())
	must.SliceEmpty(t, f.waiting)

	status := func(ready bool) func(*fleet, *simtest.Sim) error {
		return func(f *fleet, s *simtest.Sim) error {
			node := s.Node(f.nodes["a"][0])
			value := structs.NodeStatusDown
			if ready {
				value = structs.NodeStatusReady
			}
			err := s.State.UpdateNodeStatus(structs.NodeUpdateStatusRequestType, s.Next(), node.ID, value, time.Now().Unix(), nil)
			s.NodeEvals(s.Node(node.Name))
			return err
		}
	}
	setHooks(t, map[string]func(*fleet, *simtest.Sim) error{"down": status(false), "up": status(true)})
	web := fleetJob("web", 5, 3000, 500, nil)
	events := append([]simtest.Event{hook("down"), {Kind: simtest.JobRegister, Job: &web}}, fleetTicks(100)...)
	events = append(append(events, hook("up")), fleetTicks(20)...)
	f = runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 1, max: 30}}, nil, 5, events...)
	t.Logf("scales %s", f.scales())
	must.Eq(t, 1, f.history["a"][100], must.Sprint("the node is down"))
	must.SliceEmpty(t, f.waiting)
	must.StrContains(t, f.reasons[0], "none of its nodes is ready")
}
