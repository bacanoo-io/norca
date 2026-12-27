// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestServiceSched_Spread_TwoAttributes places a job that is spread over the
// datacenters, with a group that is spread over the racks as well. Neither
// spread gives way to the other: the count per datacenter and the count per
// rack are both the wanted ones. Each datacenter has both racks, so both can
// be met.
func TestServiceSched_Spread_TwoAttributes(t *testing.T) {
	ci.Parallel(t)

	target := func(value string, percent uint8) *structs.SpreadTarget {
		return &structs.SpreadTarget{Value: value, Percent: percent}
	}
	cases := []struct {
		name  string
		racks []*structs.SpreadTarget
		want  map[string]int
	}{
		{name: "70 to 30", racks: []*structs.SpreadTarget{target("r1", 70), target("r2", 30)}, want: map[string]int{"r1": 7, "r2": 3}},
		{name: "20 to 80", racks: []*structs.SpreadTarget{target("r1", 20), target("r2", 80)}, want: map[string]int{"r1": 2, "r2": 8}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			h := NewHarness(t)

			nodes := make(map[string]*structs.Node)
			// Most nodes are in the first datacenter. Without its spread most
			// allocations would be there too.
			for dc, count := range map[string]int{"dc1": 4, "dc2": 1} {
				for _, rack := range []string{"r1", "r2"} {
					for range count {
						node := mock.Node()
						node.Datacenter = dc
						node.Meta["rack"] = rack
						must.NoError(t, node.ComputeClass())
						must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
						nodes[node.ID] = node
					}
				}
			}

			job := mock.MinJob()
			job.Datacenters = []string{"dc1", "dc2"}
			job.Spreads = []*structs.Spread{{
				Attribute:    "${node.datacenter}",
				Weight:       100,
				SpreadTarget: []*structs.SpreadTarget{target("dc1", 50), target("dc2", 50)},
			}}
			job.TaskGroups[0].Count = 10
			job.TaskGroups[0].Spreads = []*structs.Spread{{
				Attribute:    "${meta.rack}",
				Weight:       100,
				SpreadTarget: tc.racks,
			}}
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

			eval := &structs.Evaluation{
				Namespace:   job.Namespace,
				ID:          uuid.Generate(),
				Priority:    job.Priority,
				TriggeredBy: structs.EvalTriggerJobRegister,
				JobID:       job.ID,
				Status:      structs.EvalStatusPending,
			}
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
			must.NoError(t, h.Process(NewServiceScheduler, eval))
			h.AssertEvalStatus(t, structs.EvalStatusComplete)

			allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, false)
			must.NoError(t, err)
			must.Len(t, 10, allocs)
			datacenters, racks := make(map[string]int), make(map[string]int)
			for _, alloc := range allocs {
				datacenters[nodes[alloc.NodeID].Datacenter]++
				racks[nodes[alloc.NodeID].Meta["rack"]]++
			}
			must.Eq(t, map[string]int{"dc1": 5, "dc2": 5}, datacenters)
			must.Eq(t, tc.want, racks)
		})
	}
}
