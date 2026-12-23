// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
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
