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

// largeFailedJob returns a job with 2000 allocations in 50 groups, and 200 versions that failed,
// with that many canaries.
func largeFailedJob(tb testing.TB, canaries int) (*Harness, *structs.Job, []*structs.Allocation) {
	h := NewHarness(tb)
	job := rvJob(40)
	tg := job.TaskGroups[0]
	job.TaskGroups = nil
	for i := range 50 {
		g := tg.Copy()
		g.Name = fmt.Sprintf("g%d", i)
		rvUpdate(1, canaries)(g)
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
			d.TaskGroups[g.Name] = &structs.DeploymentState{DesiredTotal: 40, DesiredCanaries: canaries}
		}
		must.NoError(tb, h.State.UpsertDeployment(h.NextIndex(), d))
	}
	allocs, err = h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(tb, err)
	return h, stored, allocs
}

// The version of each place of all groups.
func BenchmarkPlaceVersions(b *testing.B) {
	for name, hold := range map[string]versionHold{"canaries failed": holdPromotion, "rollouts failed": holdFailure} {
		b.Run(name, func(b *testing.B) {
			canaries := 0
			if hold == holdPromotion {
				canaries = 1
			}
			h, job, allocs := largeFailedJob(b, canaries)
			snap, err := h.State.Snapshot()
			must.NoError(b, err)
			for b.Loop() {
				v := &placeVersions{state: snap, job: job}
				for _, tg := range job.TaskGroups {
					for range tg.Count {
						p, err := v.of(tg.Name, hold, nil)
						must.NoError(b, err)
						must.Eq(b, allocs[0].Job.Version, p.job.Version)
					}
				}
			}
		})
	}
}

func BenchmarkPlacementSim_Drained(b *testing.B) {
	h, _, allocs := largeFailedJob(b, 1)
	snap, err := h.State.Snapshot()
	must.NoError(b, err)
	sim, i := NewPlacementSim(hclog.NewNullLogger(), snap), 0
	for b.Loop() {
		_, err := sim.Drained(allocs[i%len(allocs)])
		must.NoError(b, err)
		i++
	}
}
