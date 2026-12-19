// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package deploymentwatcher

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// promotionRecorder keeps the promotion requests of a watcher; the watcher
// under test calls no other trigger.
type promotionRecorder struct {
	deploymentTriggers
	promotions []*structs.ApplyDeploymentPromoteRequest
}

func (r *promotionRecorder) upsertDeploymentPromotion(req *structs.ApplyDeploymentPromoteRequest) (uint64, error) {
	r.promotions = append(r.promotions, req)
	return 1, nil
}

// TestDeploymentWatcher_AutoPromoteAfterCanaryReplaced auto promotes a group
// of one canary whose first canary may have been stopped by a drain and
// replaced.
func TestDeploymentWatcher_AutoPromoteAfterCanaryReplaced(t *testing.T) {
	type canary struct {
		desired, client string
		healthy         *bool
	}
	running := func(healthy *bool) canary {
		return canary{structs.AllocDesiredStatusRun, structs.AllocClientStatusRunning, healthy}
	}
	drained := canary{structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete, pointer.Of(true)}

	cases := []struct {
		name     string
		canaries []canary
		promote  bool
	}{
		{name: "one healthy canary", canaries: []canary{running(pointer.Of(true))}, promote: true},
		{name: "one canary without health yet", canaries: []canary{running(nil)}},
		{name: "drained canary and healthy replacement", canaries: []canary{drained, running(pointer.Of(true))}, promote: true},
		{name: "drained canary and replacement without health yet", canaries: []canary{drained, running(nil)}},
		{name: "drained canary and unhealthy replacement", canaries: []canary{drained, running(pointer.Of(false))}},
		{name: "only the drained canary", canaries: []canary{drained}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := mock.Job()
			d := mock.Deployment()
			d.JobID = job.ID
			d.TaskGroups = map[string]*structs.DeploymentState{
				"web": {AutoPromote: true, DesiredCanaries: 1, DesiredTotal: 2},
			}

			var allocs []*structs.AllocListStub
			for _, c := range tc.canaries {
				a := mock.Alloc()
				a.DeploymentID = d.ID
				a.DesiredStatus = c.desired
				a.ClientStatus = c.client
				a.DeploymentStatus = &structs.AllocDeploymentStatus{Canary: true, Healthy: c.healthy}
				d.TaskGroups["web"].PlacedCanaries = append(d.TaskGroups["web"].PlacedCanaries, a.ID)
				allocs = append(allocs, a.Stub(nil))
			}

			rec := &promotionRecorder{}
			w := &deploymentWatcher{deploymentTriggers: rec, d: d, j: job, deploymentID: d.ID}
			if err := w.autoPromoteDeployment(allocs); err != nil {
				t.Fatal(err)
			}
			if promoted := len(rec.promotions) == 1; promoted != tc.promote {
				t.Fatalf("promoted = %v, want %v", promoted, tc.promote)
			}
		})
	}
}
