// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The gauges are a mean of the last minutes, and a node that joined is not on its way any more. What
// the mean lacks of it is added, with the room that it really has.
func TestCountJoined(t *testing.T) {
	ci.Parallel(t)
	type change = func(h *harness, nodes []*structs.Node) // the newest node is the first
	for _, tc := range []struct {
		name        string
		nodes, free float64 // of the gauges; the state has 4 nodes
		change      change
		unknown     bool
		wantNodes   float64
		wantFree    float64
	}{
		{name: "the gauges know all nodes", nodes: 4, free: 1, wantNodes: 4, wantFree: 1},
		{name: "two joined", nodes: 2, free: 0, wantNodes: 4, wantFree: 2},
		{name: "two joined, and half of the mean has them", nodes: 3, free: 1, wantNodes: 4, wantFree: 2},
		{name: "a part of one", nodes: 3.75, free: 0.75, wantNodes: 4, wantFree: 1},
		{name: "one went away, and is in the mean still", nodes: 5, free: 1, wantNodes: 5, wantFree: 1},
		{name: "the gauges can't be read", unknown: true},
		{name: "work was placed on one of the two", nodes: 2, free: 0, wantNodes: 4, wantFree: 1.5,
			change: func(h *harness, nodes []*structs.Node) { halfFull(h, nodes[0]) }},
		{name: "work on an old node is in the gauges", nodes: 2, free: 0, wantNodes: 4, wantFree: 2,
			change: func(h *harness, nodes []*structs.Node) { halfFull(h, nodes[3]) }},
		{name: "one of the two takes no work", nodes: 2, free: 0, wantNodes: 3, wantFree: 1,
			change: func(h *harness, nodes []*structs.Node) {
				nodes[1].SchedulingEligibility = structs.NodeSchedulingIneligible
			}},
		{name: "one of the two is down", nodes: 2, free: 0, wantNodes: 3, wantFree: 1,
			change: func(h *harness, nodes []*structs.Node) { nodes[1].Status = structs.NodeStatusDown }},
		{name: "an old node is back from a drain", nodes: 3, free: 0, wantNodes: 4, wantFree: 0.5,
			change: func(h *harness, nodes []*structs.Node) {
				halfFull(h, nodes[3])
				nodes[3].Events = append(nodes[3].Events, &structs.NodeEvent{
					Subsystem: structs.NodeEventSubsystemDrain, Timestamp: h.clock.Now().Add(-time.Second)})
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, structs.ScalingPolicyEngineExternal, targetValuePolicy(nil), nil)
			var nodes []*structs.Node
			for i := range 4 {
				node := mock.Node()
				node.CreateIndex = uint64(100 - i)
				node.Events = []*structs.NodeEvent{{Subsystem: structs.NodeEventSubsystemCluster,
					Timestamp: h.clock.Now().Add(-time.Duration(i+1) * time.Hour)}}
				nodes = append(nodes, node)
			}
			if tc.change != nil {
				tc.change(h, nodes)
			}
			g := &demandGroup{name: "a", members: nodes, freeNodes: tc.nodes, free: tc.free, freeKnown: !tc.unknown,
				size: NodeSize{CPU: 3900, Memory: 7936}, sizeKnown: true}
			d := &demandRun{r: h.runner, now: h.clock.Now(), groups: []*demandGroup{g}}
			d.countJoined()
			must.InDelta(t, tc.wantNodes, g.freeNodes, 1e-9)
			must.InDelta(t, tc.wantFree, g.free, 1e-9)
			must.Eq(t, uint64(100), nodes[0].CreateIndex, must.Sprint("the members keep their order"))
		})
	}
}

// halfFull puts work on half of the memory of the node.
func halfFull(h *harness, node *structs.Node) {
	alloc := mock.Alloc()
	alloc.NodeID = node.ID
	alloc.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{
		"web": {Memory: structs.AllocatedMemoryResources{MemoryMB: 3968}},
	}}
	h.index++
	must.NoError(h.t, h.store.UpsertAllocs(structs.MsgTypeTestSetup, h.index, []*structs.Allocation{alloc}))
}
