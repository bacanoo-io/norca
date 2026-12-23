// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BenchmarkBinPackIterator_Preemption ranks one node with 100 running allocations. Each
// has 100 MHz and 64 MB, a static port and one of 100 GPUs, so all 10000 MHz and GPUs
// are in use, and their priorities are 10 to 50.
func BenchmarkBinPackIterator_Preemption(b *testing.B) {
	const allocs = 100
	node := modelNode("a", allocs)
	node.ReservedResources, node.Reserved = nil, nil
	node.NodeResources.Cpu.CpuShares = 100 * allocs
	node.NodeResources.Memory.MemoryMB = 128 * allocs
	device := node.NodeResources.Devices[0]
	var existing []*structs.Allocation
	for i := range allocs {
		alloc := numbered(node, uint64(100+i), 10+10*(i%5), 100, 64, 0)
		withPorts(alloc, false, "default", 1000+i)
		alloc.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{{
			Vendor: device.Vendor, Type: device.Type, Name: device.Name, DeviceIDs: []string{device.Instances[i].ID},
		}}
		existing = append(existing, alloc)
	}

	port := structs.Networks{{Mode: "host", ReservedPorts: []structs.Port{{Label: "http", Value: 1004, HostNetwork: "default"}}}}
	gpus := func(count uint64) []*structs.RequestedDevice {
		return []*structs.RequestedDevice{{Name: "gpu", Count: count}}
	}
	for _, tc := range []struct {
		name     string
		running  int
		networks structs.Networks
		ask      *structs.Resources
		victims  bool
	}{
		{name: "no preemption", running: allocs / 2, ask: &structs.Resources{CPU: 2000, MemoryMB: 64, Devices: gpus(2)}},
		{name: "CPU for 10", running: allocs, ask: &structs.Resources{CPU: 1000, MemoryMB: 64}, victims: true},
		{name: "CPU for 50", running: allocs, ask: &structs.Resources{CPU: 5000, MemoryMB: 64}, victims: true},
		{name: "port and CPU for 10", running: allocs, networks: port, ask: &structs.Resources{CPU: 1000, MemoryMB: 64}, victims: true},
		{name: "port, GPUs and CPU for 10", running: allocs, networks: port, ask: &structs.Resources{CPU: 1000, MemoryMB: 64, Devices: gpus(4)}, victims: true},
		{name: "port, 50 GPUs and CPU for 60", running: allocs, networks: port, ask: &structs.Resources{CPU: 6000, MemoryMB: 64, Devices: gpus(50)}, victims: true},
		{name: "50 GPUs and little CPU", running: allocs, networks: port, ask: &structs.Resources{CPU: 10, MemoryMB: 64, Devices: gpus(50)}, victims: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			_, ctx := testContext(b)
			job := mock.Job()
			job.Priority = placingPriority
			group := &structs.TaskGroup{
				Name: "web", EphemeralDisk: &structs.EphemeralDisk{SizeMB: 10}, Networks: tc.networks,
				Tasks: []*structs.Task{{Name: "web", Resources: tc.ask}},
			}
			b.ReportAllocs()
			victims := 0
			for b.Loop() {
				option := &RankedNode{Node: node, Proposed: slices.Clone(existing[:tc.running])}
				iter := NewBinPackIterator(ctx, NewStaticRankIterator(ctx, []*RankedNode{option}), true, job.Priority)
				iter.SetJob(job)
				iter.SetTaskGroup(group)
				option = iter.Next()
				if option == nil {
					b.Fatal("the node is refused")
				}
				victims = len(option.PreemptedAllocs)
			}
			must.Eq(b, tc.victims, victims > 0)
			b.ReportMetric(float64(victims), "victims")
		})
	}
}
