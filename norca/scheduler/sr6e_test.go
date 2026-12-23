// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// sr6eRounds runs a rolling update until nothing changes any more, and returns the fewest
// live allocations of each group on the way, those at the end, and the number of rounds.
func sr6eRounds(t *testing.T, c *sr6Cluster, job, next *structs.Job, most int) (fewest, end map[string]int, rounds int) {
	t.Helper()
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	time.Sleep(60 * time.Millisecond)
	c.register(next)
	fewest = make(map[string]int)
	for _, tg := range job.TaskGroups {
		fewest[tg.Name] = len(c.nodes) * tg.Count
	}
	quiet := 0
	for rounds = 0; rounds < most && quiet < 3; rounds++ {
		plan, _ := c.evaluate(next, structs.EvalTriggerRollingUpdate, false)
		quiet++
		if plan != nil && len(plan.NodeUpdate)+len(plan.NodeAllocation) > 0 {
			quiet = 0
		}
		end = make(map[string]int)
		for _, allocs := range c.live(job) {
			for _, a := range allocs {
				end[a.TaskGroup]++
			}
		}
		t.Logf("round %d: live %v", rounds, end)
		for name := range fewest {
			fewest[name] = min(fewest[name], end[name])
		}
		allocs, err := c.State.AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		var ended []*structs.Allocation
		for _, a := range allocs {
			if a.ServerTerminalStatus() && !a.ClientTerminalStatus() {
				a = a.Copy()
				a.ClientStatus = structs.AllocClientStatusComplete
				ended = append(ended, a)
			}
		}
		must.NoError(t, c.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.NextIndex(), ended))
		c.report(job, structs.AllocClientStatusRunning)
		time.Sleep(60 * time.Millisecond)
	}
	return fewest, end, rounds
}

// How many allocations of a group run at least while an update goes over ten nodes. The new
// version of a fits beside the new one of b, but not beside the old one: a node changes both
// together, and nothing of a has to stop before the turn of b.
func TestSystemSched_FewestDuringUpdate(t *testing.T) {
	rolling := func(parallel int) *structs.UpdateStrategy {
		return &structs.UpdateStrategy{MaxParallel: parallel, Stagger: 50 * time.Millisecond}
	}
	for _, tc := range []struct {
		name      string
		groups    []string
		count     int
		parallel  []int // of the job when there is one, else of each group
		old, next []int // MHz of each group
		partly    bool  // the first group runs on five of the nodes only
		fewest    []int
	}{
		{name: "same limit", groups: []string{"a", "b"}, count: 1, parallel: []int{1},
			old: []int{1500, 1500}, next: []int{2500, 1000}, fewest: []int{9, 9}},
		{name: "same limit, one group on some nodes", groups: []string{"a", "b"}, count: 1, parallel: []int{1}, partly: true,
			old: []int{1500, 1500}, next: []int{2500, 1000}, fewest: []int{4, 9}},
		{name: "own limits", groups: []string{"a", "b"}, count: 1, parallel: []int{2, 1},
			old: []int{1500, 1500}, next: []int{2500, 1000}, fewest: []int{8, 9}},
		{name: "own limits, far apart", groups: []string{"a", "b"}, count: 1, parallel: []int{5, 1},
			old: []int{1500, 1500}, next: []int{2500, 1000}, fewest: []int{5, 9}},
		{name: "one limit only", groups: []string{"a", "b"}, count: 1, parallel: []int{0, 1},
			old: []int{1500, 1500}, next: []int{2500, 1000}, fewest: []int{9, 9}},
		{name: "count 3, one of the new fits", groups: []string{"a"}, count: 3, parallel: []int{1},
			old: []int{500}, next: []int{3500}, fewest: []int{30}},
		{name: "both together do not fit", groups: []string{"a", "b"}, count: 1, parallel: []int{0},
			old: []int{1500, 1500}, next: []int{2500, 2500}, fewest: []int{10, 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSR6Cluster(t, 0)
			for i := range 10 {
				zone := "a"
				if i%2 == 1 {
					zone = "b"
				}
				c.nodes = append(c.nodes, sr6Node(t, c.Harness, "dc1", "default", zone))
			}
			job := sr6Job(structs.JobTypeSystem, tc.groups...)
			if tc.partly {
				job.TaskGroups[0].Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: "a", Operand: "="}}
			}
			for i, tg := range job.TaskGroups {
				tg.Count = tc.count
				tg.Tasks[0].Resources.CPU = tc.old[i]
				if len(tc.parallel) > 1 && tc.parallel[i] > 0 {
					tg.Update = rolling(tc.parallel[i])
				}
			}
			if len(tc.parallel) == 1 && tc.parallel[0] > 0 {
				job.Update = *rolling(tc.parallel[0])
			}
			next := sr6Change(job, func(j *structs.Job) {
				for i, tg := range j.TaskGroups {
					tg.Tasks[0].Resources.CPU = tc.next[i]
				}
			})
			fewest, end, rounds := sr6eRounds(t, c, job, next, 60)
			t.Logf("RESULT %s: fewest %v, end %v, rounds %d", tc.name, fewest, end, rounds)
			for i, name := range tc.groups {
				if fewest[name] < tc.fewest[i] {
					t.Errorf("group %s: %d run at some time, expected at least %d", name, fewest[name], tc.fewest[i])
				}
			}
		})
	}
}
