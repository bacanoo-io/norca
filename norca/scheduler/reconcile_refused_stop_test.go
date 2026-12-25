// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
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
