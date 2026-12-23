// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package deploymentwatcher

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"golang.org/x/time/rate"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An allocation that fails after it was healthy keeps that mark: the client sets the
// health once. The scheduler reschedules it as long as its reschedule block allows it.
// After that the deployment fails, and goes back to the stable version with auto_revert,
// also without a progress deadline. One that is replaced, or stopped, does not fail it.
func TestDeploymentWatcher_HealthyFailed(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name     string
		attempts int
		healthy  bool
		change   func(*structs.Allocation)
		deadline time.Duration
		fails    bool
		allows   bool
	}{
		{name: "attempts left", attempts: 1, healthy: true, deadline: time.Minute},
		{name: "attempts left, no deadline", attempts: 1, healthy: true},
		{name: "none left", healthy: true, deadline: time.Minute, fails: true},
		{name: "none left, no deadline", healthy: true, fails: true},
		{name: "replaced", healthy: true, deadline: time.Minute, change: func(a *structs.Allocation) { a.NextAllocation = "next" }},
		{name: "stopped", healthy: true, deadline: time.Minute, change: func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop }},
		{name: "runs", healthy: true, deadline: time.Minute, change: func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusRunning }},
		{name: "unhealthy, attempts left", attempts: 1, deadline: time.Minute, allows: true},
		{name: "unhealthy, none left", deadline: time.Minute, fails: true},
	} {
		for _, revert := range []bool{false, true} {
			t.Run(tc.name, func(t *testing.T) {
				job, d := mock.Job(), mock.Deployment()
				job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Attempts: tc.attempts, Interval: time.Hour, Delay: 5 * time.Second, DelayFunction: "constant"}
				d.JobID = job.ID
				d.TaskGroups = map[string]*structs.DeploymentState{"web": {DesiredTotal: 2, ProgressDeadline: tc.deadline, AutoRevert: revert}}
				a := mock.Alloc()
				a.DeploymentID, a.ClientStatus = d.ID, structs.AllocClientStatusFailed
				a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(tc.healthy)}
				if tc.change != nil {
					tc.change(a)
				}

				w := &deploymentWatcher{d: d, j: job, deploymentID: d.ID, state: state.TestStateStore(t),
					ctx: t.Context(), queryLimiter: rate.NewLimiter(rate.Inf, 1), logger: testlog.HCLogger(t)}
				res, err := w.handleAllocUpdate([]*structs.AllocListStub{a.Stub(nil)})
				must.NoError(t, err)
				must.Eq(t, tc.fails, res.failDeployment)
				must.Eq(t, tc.fails && revert, res.rollback)
				must.Eq(t, tc.allows, len(res.allowReplacements) == 1)
			})
		}
	}
}
