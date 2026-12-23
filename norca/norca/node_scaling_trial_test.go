// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/shoenig/test/must"
)

// agentJob is a system job that takes 1200 of the 4000 MHz of each node.
func agentJob() simtest.JobSpec {
	return fleetJob("agent", 1, 1200, 100, func(j *simtest.JobSpec) { j.Type = structs.JobTypeSystem })
}

// TestFleet_TrialNodeGoesAgain: work fits only without the system job. One node of each
// group tells it, and must go again when nothing but the system job runs there.
func TestFleet_TrialNodeGoesAgain(t *testing.T) {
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
		if left > 0 {
			t.Errorf("%d groups: %d nodes are left", n, left)
		}
	}
}

// TestFleet_TrialForEachNewJob: a batch job with a new name each half hour that does not
// fit beside the system job. What became of the first node counts for the others.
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
	must.LessEq(t, 1, f.made)
	must.Eq(t, 0, f.scale("a"))
}

// TestFleet_WhatTheNodeShowed: a node showed that work has no room beside the system job,
// and is gone. What changes that brings one node to try, and the others when it helps.
// Nothing else does.
func TestFleet_WhatTheNodeShowed(t *testing.T) {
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
		{"nothing", nil, 1, 0},
		{"a new leader", []simtest.Event{hook("leader")}, 1, 0},
		{"another job", []simtest.Event{{Kind: simtest.JobRegister, Job: &other}}, 1, 0},
		{"another job with a new leader", []simtest.Event{hook("leader"), {Kind: simtest.JobRegister, Job: &other}}, 1, 0},
		{"a new template", []simtest.Event{hook("template")}, 2, 0},
		{"a new template with a new leader", []simtest.Event{hook("template"), hook("leader")}, 2, 0},
		{"the same size of the system job", []simtest.Event{{Kind: simtest.JobRegister, Job: next(1200)}}, 2, 0},
		{"a smaller system job", []simtest.Event{{Kind: simtest.JobRegister, Job: next(500)}}, 5, 4},
		{"no system job", []simtest.Event{{Kind: simtest.JobStop, Name: "agent", Job: &simtest.JobSpec{Name: "agent"}}}, 5, 4},
		{"no system job with a new leader", []simtest.Event{
			{Kind: simtest.JobStop, Name: "agent", Job: &simtest.JobSpec{Name: "agent"}}, hook("leader"),
		}, 5, 4},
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
	must.Eq(t, 0, f.scale("a"))
}

// TestFleet_SystemJobAlone: a group with nothing but a system job goes to its minimum of 0.
func TestFleet_SystemJobAlone(t *testing.T) {
	light := agentJob()
	light.Groups[0].Tasks[0].CPU = 100
	for _, tc := range []struct {
		start int
		agent simtest.JobSpec
	}{{1, light}, {5, light}, {2, agentJob()}} {
		g := &fleetGroup{name: "a", node: fleetNode("dc1"), start: tc.start, max: 30, spec: scaleDownSpec()}
		f := runFleet(t, 1, nil, []*fleetGroup{g}, []simtest.JobSpec{tc.agent}, 480)
		if f.scale("a") > 0 {
			t.Errorf("from %d nodes: %s", tc.start, f.scales())
		}
	}
}

// TestFleet_WorkOfManySizes: 5 jobs of other sizes that do not fit beside the system job, at
// once and one each half hour. Each that takes less than all before it is new work.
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
		most  int
	}{
		"at once": {atOnce, 960, nil, 5},
		"later":   {nil, 5, append(later, fleetTicks(660)...), 2},
	} {
		f := runFleet(t, 1, nil, oneGroup(scaleDownSpec()), append([]simtest.JobSpec{agentJob()}, tc.jobs...), tc.ticks, tc.after...)
		t.Logf("%s: %d nodes made, scales %s", name, f.made, f.scales())
		must.LessEq(t, tc.most, f.made, must.Sprint(name))
		must.Eq(t, 0, f.scale("a"), must.Sprint(name))
	}
}

// TestFleet_SystemJobChangesOften: a new version of the system job each 10 minutes for 8
// hours. The work that has no room beside it gets one node at once and one in an hour.
func TestFleet_SystemJobChangesOften(t *testing.T) {
	var after []simtest.Event
	for i := range 48 {
		agent := agentJob()
		agent.Rev = i + 1
		after = append(append(after, simtest.Event{Kind: simtest.JobRegister, Job: &agent}), fleetTicks(20)...)
	}
	f := runFleet(t, 1, nil, oneGroup(scaleDownSpec()), []simtest.JobSpec{agentJob(), fleetJob("web", 4, 3000, 500, nil)}, 5, after...)
	t.Logf("%d nodes made, scales %s", f.made, f.scales())
	must.Between(t, 2, f.made, 10)
}
