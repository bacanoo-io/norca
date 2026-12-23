// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"math"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestDiskOf(t *testing.T) {
	ci.Parallel(t)
	must.Eq(t, math.Inf(1), diskOf(nil, 0))
	must.Eq(t, math.Inf(1), diskOf(float64(0), 500))
	must.Eq(t, 700.0, diskOf(float64(1000), 300))
	must.Eq(t, 0.0, diskOf(float64(300), 300)) // known, and nothing is left
}

// A group that does not say the disk of its nodes grows, and says so once: also after a
// change of the leader.
func TestDemand_DiskUnknown(t *testing.T) {
	ci.Parallel(t)
	ctx := context.Background()
	work := bigWork(2, "dc-a")
	work[[2]string{"dc-a", "workers"}][0].Disk = 300
	size := func(disk any) map[string]any {
		allocatable := map[string]any{"cpu": float64(4000), "memory": float64(8000)}
		if disk != nil {
			allocatable["disk"] = disk
		}
		return map[string]any{"allocatable": allocatable}
	}
	for _, tc := range []struct {
		name     string
		group    testGroup
		want     map[string]int64
		warnings int
	}{
		{"status without a disk", testGroup{status: size(nil)}, map[string]int64{"workers-a": 3}, 1},
		{"spec without a disk", testGroup{
			status: map[string]any{"allocatable": nil},
			spec:   map[string]any{"node": map[string]any{"capacity": map[string]any{"cpu": float64(4000), "memory": float64(8000)}}},
		}, map[string]int64{"workers-a": 3}, 1},
		{"disk too small", testGroup{status: size(float64(200))}, map[string]int64{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.group.name, tc.group.dc = "workers-a", "dc-a"
			h, objects, _ := demandHarness(t, []testGroup{tc.group}, work)
			must.NoError(t, h.runner.scaleForDemand(ctx))
			must.Eq(t, tc.want, scaledTo(objects))
			must.NoError(t, h.runner.scaleForDemand(ctx))
			h.newRunner()
			must.NoError(t, h.runner.scaleForDemand(ctx))

			log, err := h.store.ObjectEventLog(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-a")
			must.NoError(t, err)
			warnings := 0
			if log != nil {
				for _, event := range log.Events {
					if event.Reason == objectReasonDiskUnknown {
						warnings++
						must.StrContains(t, event.Message, "workers-a")
					}
				}
			}
			must.Eq(t, tc.warnings, warnings)
		})
	}
}
