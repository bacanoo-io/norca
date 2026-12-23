// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"os"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
)

func reviewRed(t *testing.T, id string) {
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skipf("open finding %s: set NORCA_REVIEW_RED to run it", id)
	}
}

func oneGroup(spec map[string]any) []*fleetGroup {
	return []*fleetGroup{{name: "a", node: fleetNode("dc1"), max: 30, spec: spec}}
}

// The system job reserves a core of 1000 MHz. The MHz of a core is known only while the
// group has a node.
func TestReview_SystemJobWithCores(t *testing.T) {
	reviewRed(t, "SR9-045")
	agent := agentJob()
	agent.Groups[0].Tasks[0].CPU, agent.Groups[0].Tasks[0].Cores = 0, 1
	f := runFleet(t, 1, nil, oneGroup(scaleDownSpec()), []simtest.JobSpec{agent, fleetJob("web", 4, 3500, 500, nil)}, 960)
	t.Logf("one job in 8 hours: %d nodes made, scales %s", f.made, f.scales())
	must.LessEq(t, 2, f.made)
}

// The 101st system job is the one that leaves no room.
func TestReview_SystemJobsAboveTheLimit(t *testing.T) {
	reviewRed(t, "SR9-045")
	for _, n := range []int{99, 100} {
		var jobs []simtest.JobSpec
		for i := range n {
			jobs = append(jobs, fleetJob(fmt.Sprintf("agent-%03d", i), 1, 1, 10, func(j *simtest.JobSpec) { j.Type = structs.JobTypeSystem }))
		}
		big := agentJob()
		big.Name = "zz"
		f := runFleet(t, 1, nil, oneGroup(scaleDownSpec()), append(jobs, big, fleetJob("web", 4, 3000, 500, nil)), 960)
		t.Logf("%d system jobs, one job in 8 hours: %d nodes made", n+1, f.made)
		if f.made > 2 {
			t.Errorf("%d nodes made", f.made)
		}
	}
}

// The system job never gets past its start: its image cannot be pulled, say.
func TestReview_SystemJobStaysPending(t *testing.T) {
	reviewRed(t, "SR9-045")
	setHooks(t, map[string]func(*fleet, *simtest.Sim) error{"pending": func(_ *fleet, s *simtest.Sim) error {
		allocs, err := s.State.AllocsByJob(nil, "default", "agent", false)
		if err != nil {
			return err
		}
		var updates []*structs.Allocation
		for _, a := range allocs {
			if a.ClientStatus == structs.AllocClientStatusRunning {
				up := a.Copy()
				up.ClientStatus = structs.AllocClientStatusPending
				updates = append(updates, up)
			}
		}
		if len(updates) == 0 {
			return nil
		}
		return s.State.UpdateAllocsFromClient(structs.AllocClientUpdateRequestType, s.Next(), updates)
	}})
	var after []simtest.Event
	for range 960 {
		after = append(append(after, fleetTicks(1)...), hook("pending"))
	}
	f := runFleet(t, 1, nil, oneGroup(scaleDownSpec()), []simtest.JobSpec{agentJob(), fleetJob("web", 4, 3000, 500, nil)}, 0, after...)
	t.Logf("one job in 8 hours: %d nodes made, scales %s", f.made, f.scales())
	must.LessEq(t, 2, f.made)
}

// 16 jobs or versions, one each half hour, and a new version of the system job each 2 hours.
func TestReview_SystemJobChangesBetween(t *testing.T) {
	for _, versions := range []bool{false, true} {
		var after []simtest.Event
		for i := range 16 {
			job := fleetJob("web", 1, 3000, 500, func(j *simtest.JobSpec) { j.Rev = i })
			if !versions {
				job.Name = fmt.Sprintf("run-%d", i)
				if i > 0 {
					last := fmt.Sprintf("run-%d", i-1)
					after = append(after, simtest.Event{Kind: simtest.JobStop, Name: last, Job: &simtest.JobSpec{Name: last}})
				}
			}
			if i%4 == 2 {
				agent := agentJob()
				agent.Rev = i
				after = append(after, simtest.Event{Kind: simtest.JobRegister, Job: &agent})
			}
			after = append(append(after, simtest.Event{Kind: simtest.JobRegister, Job: &job}), fleetTicks(60)...)
		}
		f := runFleet(t, 1, nil, oneGroup(scaleDownSpec()), []simtest.JobSpec{agentJob()}, 5, after...)
		t.Logf("versions %t: %d nodes made for 5 versions of the system job, scales %s", versions, f.made, f.scales())
		must.LessEq(t, 5, f.made)
		must.Eq(t, 0, f.scale("a"))
	}
}

// The group went to 0 with a system job, then a service that fits beside it comes.
func TestReview_BackFromZero(t *testing.T) {
	web := fleetJob("web", 3, 2500, 500, nil)
	g := oneGroup(scaleDownSpec())
	g[0].start = 2
	f := runFleet(t, 1, nil, g, []simtest.JobSpec{agentJob()}, 120, append([]simtest.Event{{Kind: simtest.JobRegister, Job: &web}}, fleetTicks(20)...)...)
	t.Logf("%s, waiting %v", f.scales(), f.waiting)
	must.Eq(t, 3, f.scale("a"))
	must.SliceEmpty(t, f.waiting)
}

// utilization_below 0 kept a group as it is, also without any work.
func TestReview_UtilizationZero(t *testing.T) {
	reviewRed(t, "SR9-046")
	g := oneGroup(map[string]any{"policy": map[string]any{"scale_down": map[string]any{"utilization_below": 0.0}}})
	g[0].start = 3
	f := runFleet(t, 1, nil, g, nil, 240)
	t.Logf("scales %s", f.scales())
	must.Eq(t, 3, f.scale("a"))
}
