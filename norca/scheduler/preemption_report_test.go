// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestBinPackIterator_NoVictimsIsReported: with preemption, a node on which nothing can
// go for a port or a device is named in the failure with the reason that it has
// without preemption.
func TestBinPackIterator_NoVictimsIsReported(t *testing.T) {
	ci.Parallel(t)

	port := []*structs.NetworkResource{{Device: "eth0", ReservedPorts: []structs.Port{{Label: "p", Value: 9000}}}}
	for _, tc := range []struct {
		name   string
		change func(*structs.TaskGroup)
		reason string
	}{
		{"port of the group", func(tg *structs.TaskGroup) {
			tg.Networks = []*structs.NetworkResource{{Mode: "host", ReservedPorts: []structs.Port{{Label: "p", Value: 9000, HostNetwork: "default"}}}}
		}, "network: reserved port collision p=9000"},
		{"port of a task", func(tg *structs.TaskGroup) { tg.Tasks[0].Resources.Networks = port }, "network: reserved port collision p=9000"},
		{"device", func(tg *structs.TaskGroup) {
			tg.Tasks[0].Resources.Devices = []*structs.RequestedDevice{{Name: "nvidia/gpu", Count: 9}}
		}, "devices: no devices match request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, evict := range []bool{false, true} {
				store, ctx := testContext(t)
				node := mock.NvidiaNode()
				node.NodeResources.NodeNetworks = mock.Node().NodeResources.NodeNetworks
				node.ReservedResources.Networks.ReservedHostPorts = "22,9000"
				must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 100, node))
				job := affinityJob("web", 1)
				tc.change(job.TaskGroups[0])

				iter := NewBinPackIterator(ctx, NewStaticRankIterator(ctx, []*RankedNode{{Node: node}}), evict, job.Priority)
				iter.SetJob(job)
				iter.SetTaskGroup(job.TaskGroups[0])
				must.SliceEmpty(t, collectRanked(iter))
				must.Eq(t, map[string]int{tc.reason: 1}, ctx.Metrics().DimensionExhausted, must.Sprintf("preemption: %v", evict))
				must.Eq(t, 1, ctx.Metrics().NodesExhausted)
			}
		})
	}
}

// TestBinPackIterator_ScoreAfterPreemption: a node is scored for how it is after the
// preemption, so it has the score of a node on which the victim never was.
func TestBinPackIterator_ScoreAfterPreemption(t *testing.T) {
	ci.Parallel(t)

	store, ctx := testContext(t)
	job := affinityJob("web", 1)
	job.Priority = 80
	job.TaskGroups[0].Tasks[0].Resources = &structs.Resources{CPU: 3000, MemoryMB: 256}
	small := affinityJob("small", 2)
	small.Priority = 75 // stays
	victim := affinityJob("victim", 1)
	victim.Priority = 20

	var ranked []*RankedNode
	var allocs []*structs.Allocation
	for i := range 2 {
		node := mock.Node()
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, uint64(100+i), node))
		ranked = append(ranked, &RankedNode{Node: node})
		allocs = append(allocs, affinityAlloc(small, node, i, 200))
	}
	allocs = append(allocs, affinityAlloc(victim, ranked[0].Node, 0, 3000))
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 110, allocs))

	iter := NewBinPackIterator(ctx, NewStaticRankIterator(ctx, ranked), true, job.Priority)
	iter.SetJob(job)
	iter.SetTaskGroup(job.TaskGroups[0])
	got := collectRanked(iter)
	must.Len(t, 2, got)
	must.Len(t, 1, got[0].PreemptedAllocs)
	must.SliceEmpty(t, got[1].PreemptedAllocs)
	must.Eq(t, got[1].Scores, got[0].Scores)
}
