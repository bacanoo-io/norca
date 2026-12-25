// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The applier takes a plan by nodes. It can take the replacement of a failed allocation,
// and refuse the stop of the failed one together with something else on the node of that.
// The next evaluation stops it, and does nothing else.
func TestReconciler_FailedReplacedIsStopped(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for _, jobType := range []string{structs.JobTypeService, structs.JobTypeBatch} {
		for name, tc := range map[string]struct {
			next func(*structs.Allocation)
			old  func(*structs.Allocation)
			want []int // the indexes that stop
		}{
			"replacement runs":    {next: func(*structs.Allocation) {}, want: []int{0}},
			"replacement failed":  {next: rvFailedAt(now), want: []int{0}},
			"already stopped":     {next: func(*structs.Allocation) {}, old: biDesired(structs.AllocDesiredStatusStop, allocRescheduled)},
			"kept after a return": {next: biDesired(structs.AllocDesiredStatusStop, allocReconnected), old: func(a *structs.Allocation) { rvReturned(a, now.Add(-time.Minute)) }},
		} {
			t.Run(jobType+"/"+name, func(t *testing.T) {
				job := rvJob(1, rvMaxDisconnect(time.Hour))
				job.Type = jobType
				old, next := rvAlloc(job, 0, rvFailedAt(now)), rvAlloc(job, 0, tc.next)
				next.CreateTime = now.Add(-time.Hour).UnixNano()
				if tc.old != nil {
					tc.old(old)
				}
				old.ClientStatus = structs.AllocClientStatusFailed
				rvReplacedBy(old, next)

				r := rvCase{job: job, allocs: []*structs.Allocation{old, next}}.run(t)
				must.Eq(t, append([]int{}, tc.want...), rvStopped(r))
				must.SliceEmpty(t, r.place)
				for _, stop := range r.stop {
					must.Eq(t, old.ID, stop.alloc.ID)
					must.Eq(t, allocRescheduled, stop.statusDescription)
				}
			})
		}
	}
}

// The deployment wants two canaries. The one with index 0 failed and has its replacement, but
// the applier refused its stop. The one with index 1 is lost: it is placed again. The failed one
// is no canary that is there.
func TestReconciler_LostCanaryBesideRefusedStop(t *testing.T) {
	ci.Parallel(t)
	for _, refused := range []bool{false, true} {
		now := time.Now()
		old := rvJob(3, rvUpdate(1, 2))
		job := rvNext(old)
		d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 2})
		d.ID = uuid.Generate()
		canary := func(index int, change ...func(*structs.Allocation)) *structs.Allocation {
			a := rvAlloc(job, index, append(change, func(a *structs.Allocation) {
				a.DeploymentID, a.DeploymentStatus = d.ID, &structs.AllocDeploymentStatus{Canary: true}
			})...)
			d.TaskGroups["web"].PlacedCanaries = append(d.TaskGroups["web"].PlacedCanaries, a.ID)
			return a
		}
		failed, next, lost := canary(0, rvFailedAt(now)), canary(0), canary(1)
		rvReplacedBy(failed, next)
		if !refused {
			failed.DesiredStatus, failed.DesiredDescription = structs.AllocDesiredStatusStop, allocRescheduled
		}
		r := rvCase{job: job, deployment: d, now: now,
			allocs: []*structs.Allocation{rvAlloc(old, 0), rvAlloc(old, 1), rvAlloc(old, 2), failed, next, lost},
			nodes:  rvNodes(structs.NodeStatusDown, lost)}.run(t)
		must.Eq(t, 1, len(r.place), must.Sprintf("canaries placed, stop refused before: %v", refused))
	}
}
