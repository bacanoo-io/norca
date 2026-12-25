// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// web[0] was lost and had no room. Then the node of web[2] goes down and another one comes:
// web[0] gets it. web[2] is placed when there is one more. Both know what they replace.
func TestServiceSched_LowestMissingIndexFirst(t *testing.T) {
	ci.Parallel(t)
	g := newGatePrevious(t, 3, 3)
	allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
	must.NoError(t, err)
	first := map[int]*structs.Allocation{}
	for _, a := range allocs {
		first[int(a.Index())] = a
	}
	g.lose(0)
	g.runs(1, 2)

	g.node(first[2].NodeID, structs.NodeStatusDown)
	g.node(first[0].NodeID, structs.NodeStatusReady)
	g.eval()
	g.runs(0, 1)
	for _, n := range g.nodes {
		g.node(n.ID, structs.NodeStatusReady)
	}
	g.eval()
	g.runs(0, 1, 2)

	allocs, err = g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
	must.NoError(t, err)
	for _, a := range allocs {
		if !a.TerminalStatus() && a.Index() != 1 {
			must.Eq(t, first[int(a.Index())].ID, a.PreviousAllocation, must.Sprint(a.Name))
		}
	}
}

// The group has a count of 3, and one with an index above it runs, so that there is one place
// for a lost allocation and a lower index that is missing. The lower one gets it, also while
// a deployment is paused, as the lost one would.
func TestReconciler_LostBehindMissingIndex(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3, rvUpdate(1, 0))
	lost := func(index int) *structs.Allocation { return rvAlloc(job, index) }
	paused := rvDeployment(job, structs.DeploymentState{DesiredTotal: 3})
	paused.Status = structs.DeploymentStatusPaused
	for i, tc := range []struct {
		runs, lost, unplaced []int
		want                 []int
	}{
		{runs: []int{1, 3}, lost: []int{2}, want: []int{0}},
		{runs: []int{1, 3}, lost: []int{2}, unplaced: []int{0}, want: []int{0}},
		{runs: []int{1, 3}, lost: []int{0}, want: []int{0}},
		{runs: []int{3}, lost: []int{1, 2}, want: []int{0, 1}},
		{runs: []int{3}, lost: []int{0, 2}, want: []int{0, 1}},
		{runs: []int{0, 1}, lost: []int{2}, want: []int{2}},
	} {
		for _, deployment := range []*structs.Deployment{nil, paused} {
			t.Run(fmt.Sprintf("%d, paused %v", i, deployment != nil), func(t *testing.T) {
				var allocs, gone []*structs.Allocation
				for _, index := range tc.runs {
					allocs = append(allocs, rvAlloc(job, index))
				}
				for _, index := range tc.lost {
					gone = append(gone, lost(index))
				}
				before := map[int]string{}
				for _, index := range tc.unplaced {
					old := rvAlloc(job, index, rvStoppedLost(time.Now()))
					before[index] = old.ID
					allocs = append(allocs, old)
				}
				for _, a := range gone {
					before[int(a.Index())] = a.ID
				}
				r := rvCase{job: job, deployment: deployment, allocs: append(allocs, gone...),
					nodes: rvNodes(structs.NodeStatusDown, gone...)}.run(t)
				must.Eq(t, append([]int{}, tc.want...), append([]int{}, rvPlaced(r)...))
				for _, p := range r.place {
					id := ""
					if p.previousAlloc != nil {
						id = p.previousAlloc.ID
					}
					must.Eq(t, before[int(structs.AllocIndexFromName(p.name, job.ID, "web"))], id, must.Sprint(p.name))
				}
			})
		}
	}
}

// Each allocation has a volume of its own, so web[0] may wait for a node that web[2] does not
// need: the lost one keeps its place.
func TestReconciler_LostBehindMissingIndex_OwnVolumes(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3, rvUpdate(1, 0))
	job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{
		"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: "data", PerAlloc: true}}
	lost := rvAlloc(job, 2)
	r := rvCase{job: job, allocs: []*structs.Allocation{rvAlloc(job, 1), rvAlloc(job, 3), lost},
		nodes: rvNodes(structs.NodeStatusDown, lost)}.run(t)
	must.Eq(t, []int{2}, rvPlaced(r))
}

// web[0] waits since an evaluation before. Its replacement names it only when it was lost: one
// that was moved had a hint for its place, and one of a job that was stopped since is history.
func TestReconciler_LinkOfUnplaced(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		change func(*structs.Allocation)
		link   bool
	}{
		"lost": {func(*structs.Allocation) {}, true},
		"lost with a hint": {func(a *structs.Allocation) {
			node := "n1"
			a.DesiredTransition.Migrate, a.DesiredTransition.MigrateNode = new(bool), &node
			*a.DesiredTransition.Migrate = true
		}, false},
		"drained": {func(a *structs.Allocation) {
			a.DesiredDescription, a.ClientStatus = allocMigrating, structs.AllocClientStatusComplete
		}, false},
		"the job was stopped": {func(a *structs.Allocation) { a.DesiredDescription = allocPlaceGone }, false},
	} {
		t.Run(name, func(t *testing.T) {
			job := rvJob(2, rvUpdate(1, 0))
			old := rvAlloc(job, 0, rvStoppedLost(time.Now()))
			tc.change(old)
			r := rvCase{job: job, allocs: []*structs.Allocation{old, rvAlloc(job, 1)}}.run(t)
			must.Eq(t, []int{0}, rvPlaced(r))
			must.Eq(t, tc.link, r.place[0].previousAlloc != nil)
		})
	}
}
