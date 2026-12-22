// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"math/rand"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestPreemptor_SameVictims: of allocations that cost the same, the newest are
// preempted, whatever the order in which the node gives them.
func TestPreemptor_SameVictims(t *testing.T) {
	ci.Parallel(t)

	node := twoModelNode()
	node.NodeResources.Networks = []*structs.NetworkResource{
		{Mode: "host", Device: "eth0", CIDR: "192.168.0.100/32", MBits: 1000},
		{Mode: "host", Device: "eth1", CIDR: "192.168.1.100/32", MBits: 1000},
	}

	// Each of four allocations has 900 MHz, 400 MBits on eth0 and one on eth1,
	// and one instance of a device: the first two of one model, the others of
	// the other one. It has two tasks, for the two networks.
	var existing []*structs.Allocation
	for i := range 4 {
		alloc := runningAlloc(node, mock.Job(), 10, 900)
		alloc.CreateIndex = uint64(100 + i)
		model := node.NodeResources.Devices[i/2]
		web := alloc.AllocatedResources.Tasks["web"]
		web.Networks = []*structs.NetworkResource{{Device: "eth0", IP: "192.168.0.100", MBits: 400}}
		web.Devices = []*structs.AllocatedDeviceResource{{
			Vendor: model.Vendor, Type: model.Type, Name: model.Name,
			DeviceIDs: []string{model.Instances[i%2].ID},
		}}
		alloc.AllocatedResources.Tasks["side"] = &structs.AllocatedTaskResources{
			Networks: []*structs.NetworkResource{{Device: "eth1", IP: "192.168.1.100", MBits: 1}},
		}
		existing = append(existing, alloc)
	}

	gpu := func(count uint64, mixed bool) func(*Preemptor, *EvalContext) []*structs.Allocation {
		return func(p *Preemptor, ctx *EvalContext) []*structs.Allocation {
			devices := newDeviceAllocator(ctx, node)
			devices.AddAllocs(existing)
			return p.PreemptForDevice(&structs.RequestedDevice{Name: "nvidia/gpu", Count: count, MixedModels: mixed}, devices)
		}
	}
	cases := []struct {
		name    string
		preempt func(*Preemptor, *EvalContext) []*structs.Allocation
		want    []*structs.Allocation
	}{
		{
			name: "group",
			preempt: func(p *Preemptor, _ *EvalContext) []*structs.Allocation {
				return p.PreemptForTaskGroup(&structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{
					"web": {Cpu: structs.AllocatedCpuResources{CpuShares: 1200}},
				}})
			},
			want: existing[3:],
		},
		{
			name: "network",
			preempt: func(p *Preemptor, _ *EvalContext) []*structs.Allocation {
				index := structs.NewNetworkIndex()
				must.NoError(t, index.SetNode(node))
				index.AddAllocs(existing[:2])
				return p.PreemptForNetwork(&structs.NetworkResource{MBits: 500}, index)
			},
			want: existing[3:],
		},
		{name: "device", preempt: gpu(1, false), want: existing[1:2]},
		{name: "devices of several models", preempt: gpu(3, true), want: existing[1:]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for range 50 {
				_, ctx := testContext(t)
				p := NewPreemptor(90, ctx, &structs.NamespacedID{ID: "placing", Namespace: "default"})
				p.SetNode(node)
				shuffled := make([]*structs.Allocation, len(existing))
				for i, j := range rand.Perm(len(existing)) {
					shuffled[i] = existing[j]
				}
				p.SetCandidates(shuffled)

				var got, want []uint64
				for _, alloc := range tc.preempt(p, ctx) {
					got = append(got, alloc.CreateIndex)
				}
				for _, alloc := range tc.want {
					want = append(want, alloc.CreateIndex)
				}
				must.SliceContainsAll(t, want, got, must.Sprint("create indexes of the victims"))
			}
		})
	}
}
