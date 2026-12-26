// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// largeCanaryJob returns a job with 2000 allocations in 50 groups, and 200 versions whose
// canaries failed.
func largeCanaryJob(tb testing.TB) (*Harness, *structs.Job, []*structs.Allocation) {
	h := NewHarness(tb)
	job := rvJob(40)
	tg := job.TaskGroups[0]
	job.TaskGroups = nil
	for i := range 50 {
		g := tg.Copy()
		g.Name = fmt.Sprintf("g%d", i)
		rvUpdate(1, 1)(g)
		job.TaskGroups = append(job.TaskGroups, g)
	}
	must.NoError(tb, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(tb, err)
	var allocs []*structs.Allocation
	for _, g := range stored.TaskGroups {
		for i := range 40 {
			a := rvAlloc(stored, i)
			a.TaskGroup, a.Name = g.Name, structs.AllocName(stored.ID, g.Name, uint(i))
			allocs = append(allocs, a)
		}
	}
	must.NoError(tb, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
	for v := range 200 {
		next := stored.Copy()
		for _, g := range next.TaskGroups {
			g.Tasks[0].Env = map[string]string{"v": fmt.Sprint(v)}
		}
		must.NoError(tb, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
		stored, err = h.State.JobByID(nil, job.Namespace, job.ID)
		must.NoError(tb, err)
		d := structs.NewDeployment(stored, 50)
		d.Status = structs.DeploymentStatusFailed
		for _, g := range stored.TaskGroups {
			d.TaskGroups[g.Name] = &structs.DeploymentState{DesiredTotal: 40, DesiredCanaries: 1}
		}
		must.NoError(tb, h.State.UpsertDeployment(h.NextIndex(), d))
	}
	allocs, err = h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(tb, err)
	return h, stored, allocs
}

// The version of each place of all groups.
func BenchmarkPlaceVersions(b *testing.B) {
	h, job, allocs := largeCanaryJob(b)
	snap, err := h.State.Snapshot()
	must.NoError(b, err)
	for b.Loop() {
		v := &placeVersions{state: snap, job: job}
		for _, tg := range job.TaskGroups {
			for range tg.Count {
				p, err := v.of(tg.Name, holdPromotion, nil)
				must.NoError(b, err)
				must.Eq(b, allocs[0].Job.Version, p.job.Version)
			}
		}
	}
}

func BenchmarkPlacementSim_Drained(b *testing.B) {
	h, _, allocs := largeCanaryJob(b)
	snap, err := h.State.Snapshot()
	must.NoError(b, err)
	sim, i := NewPlacementSim(hclog.NewNullLogger(), snap), 0
	for b.Loop() {
		_, err := sim.Drained(allocs[i%len(allocs)])
		must.NoError(b, err)
		i++
	}
}
