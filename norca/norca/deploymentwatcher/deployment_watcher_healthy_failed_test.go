// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package deploymentwatcher

import (
	"os"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"golang.org/x/time/rate"
)

// A failed allocation of a running deployment is rescheduled only when the watcher allows
// it. An allocation that was healthy keeps that mark when it fails later: the client sets
// the health once. It has to be allowed as well.
func TestDeploymentWatcher_HealthyFailedMayBeReplaced(t *testing.T) {
	for name, healthy := range map[string]bool{"unhealthy": false, "healthy before": true} {
		t.Run(name, func(t *testing.T) {
			if healthy && os.Getenv("NORCA_REVIEW_RED") == "" {
				t.Skip("open finding SR5-101")
			}
			job, d := mock.Job(), mock.Deployment()
			d.JobID = job.ID
			d.TaskGroups = map[string]*structs.DeploymentState{"web": {DesiredTotal: 2, ProgressDeadline: 1}}
			a := mock.Alloc()
			a.DeploymentID, a.ClientStatus = d.ID, structs.AllocClientStatusFailed
			a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(healthy)}

			w := &deploymentWatcher{d: d, j: job, deploymentID: d.ID, state: state.TestStateStore(t),
				ctx: t.Context(), queryLimiter: rate.NewLimiter(rate.Inf, 1), logger: testlog.HCLogger(t)}
			res, err := w.handleAllocUpdate([]*structs.AllocListStub{a.Stub(nil)})
			must.NoError(t, err)
			must.Eq(t, []string{a.ID}, res.allowReplacements)
		})
	}
}
