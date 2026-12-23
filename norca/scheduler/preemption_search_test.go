// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math/bits"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestPreemption_Search compares the victims on random nodes with a search over all sets of
// allocations that may go. A node is refused only when no set gives enough room, and no
// part of the victims is enough. The highest priority of the victims can be above the
// lowest possible one, as ports, devices and cores are looked for one after the other, but
// that is rare.
func TestPreemption_Search(t *testing.T) {
	ci.Parallel(t)

	_, ctx := testContext(t)
	preempted, refused, higher := 0, 0, 0
	for seed := range uint64(1500) {
		node, existing, group := randomPreemption(seed)
		rank := func(allocs []*structs.Allocation, evict bool) *RankedNode {
			source := NewStaticRankIterator(ctx, []*RankedNode{{Node: node, Proposed: slices.Clone(allocs)}})
			iter := NewBinPackIterator(ctx, source, evict, placingPriority)
			job := mock.Job()
			job.ID, job.Priority = "placing", placingPriority
			iter.SetJob(job)
			iter.SetTaskGroup(group)
			return iter.Next()
		}

		// A set of allocations that go is a number with a bit for each that may
		var may []*structs.Allocation
		for _, alloc := range existing {
			if placingPriority-alloc.Job.Priority >= 10 {
				may = append(may, alloc)
			}
		}
		known := make(map[int]bool)
		enough := func(goes int) bool {
			if _, ok := known[goes]; !ok {
				var gone []*structs.Allocation
				for i, alloc := range may {
					if goes&(1<<i) != 0 {
						gone = append(gone, alloc)
					}
				}
				known[goes] = rank(structs.RemoveAllocs(slices.Clone(existing), gone), false) != nil
			}
			return known[goes]
		}
		highest := func(goes int) int {
			priority := stoppingPriority
			for i, alloc := range may {
				if goes&(1<<i) != 0 {
					priority = max(priority, victimPriority(alloc))
				}
			}
			return priority
		}

		option := rank(existing, true)
		if option == nil {
			refused++
			for goes := range 1 << len(may) {
				must.False(t, enough(goes), must.Sprintf("seed %d: refused, but the set %b is enough", seed, goes))
			}
			continue
		}
		goes := 0
		for _, victim := range option.PreemptedAllocs {
			i := slices.IndexFunc(may, func(alloc *structs.Allocation) bool { return alloc.ID == victim.ID })
			must.NonNegative(t, i, must.Sprintf("seed %d: a victim may not go", seed))
			goes |= 1 << i
		}
		must.Eq(t, len(option.PreemptedAllocs), bits.OnesCount(uint(goes)), must.Sprintf("seed %d: a victim is named twice", seed))
		must.True(t, enough(goes), must.Sprintf("seed %d: the victims are not enough", seed))
		if goes == 0 {
			continue
		}
		preempted++
		for part := (goes - 1) & goes; ; part = (part - 1) & goes {
			must.False(t, enough(part), must.Sprintf("seed %d: of the victims %b the part %b is enough", seed, goes, part))
			if part == 0 {
				break
			}
		}
		for other := range 1 << len(may) {
			if highest(other) < highest(goes) && enough(other) {
				higher++
				break
			}
		}
	}
	t.Logf("%d preemptions, %d of them of a higher priority than needed, %d nodes refused", preempted, higher, refused)
	must.Greater(t, 500, preempted)
	must.Greater(t, 100, refused)
	must.Less(t, preempted/100, higher)
}

// randomPreemption returns a node with two models of GPUs, two host networks, cores to
// reserve and up to 10 allocations of 4 jobs, and a group that asks for some of it.
func randomPreemption(seed uint64) (*structs.Node, []*structs.Allocation, *structs.TaskGroup) {
	rng := rand.New(rand.NewPCG(seed, 77))
	node := portsNode()
	devices := modelNode("a", 4, "b", 4).NodeResources.Devices
	node.ReservedResources, node.Reserved = nil, nil
	node.NodeResources.Devices = devices
	node.NodeResources.Cpu = structs.NodeCpuResources{CpuShares: 4000, TotalCpuCores: 4, ReservableCpuCores: []uint16{0, 1, 2, 3}}
	freeGPUs := make([][]string, len(devices))
	for i, device := range devices {
		for _, instance := range device.Instances {
			instance.Healthy = rng.IntN(8) > 0
			freeGPUs[i] = append(freeGPUs[i], instance.ID)
		}
	}
	freeCores := []uint16{0, 1, 2, 3}
	rng.Shuffle(len(freeCores), func(i, j int) { freeCores[i], freeCores[j] = freeCores[j], freeCores[i] })

	priorities := []int{1, 10, 20, 50, 79, 80, 81, 90}
	jobs := make([]*structs.Job, 4)
	for i := range jobs {
		jobs[i] = mock.Job()
		jobs[i].ID, jobs[i].Priority = fmt.Sprint("job-", i), priorities[rng.IntN(len(priorities))]
		jobs[i].TaskGroups[0].Migrate = &structs.MigrateStrategy{MaxParallel: 1 + rng.IntN(2)}
	}

	networks := []string{"default", "public"}
	var existing []*structs.Allocation
	for i := range 10 {
		job := jobs[rng.IntN(len(jobs))]
		alloc := runningAlloc(node, job, job.Priority, int64(100*(1+rng.IntN(10))))
		alloc.ID, alloc.CreateIndex = fmt.Sprintf("%08d-0000-0000-0000-%012d", i, seed), uint64(100+i)
		alloc.AllocatedResources.Shared.DiskMB = int64(1000 * rng.IntN(15))
		web := alloc.AllocatedResources.Tasks["web"]
		web.Memory.MemoryMB = int64(128 * (1 + rng.IntN(12)))

		model, gpus, cores := rng.IntN(2), 0, 0
		if rng.IntN(2) == 0 {
			gpus = min(len(freeGPUs[model]), 1+rng.IntN(2))
		}
		if gpus > 0 {
			web.Devices = []*structs.AllocatedDeviceResource{{Vendor: "acme", Type: "gpu", Name: devices[model].Name,
				DeviceIDs: slices.Clone(freeGPUs[model][:gpus])}}
		}
		if rng.IntN(3) == 0 {
			cores = min(len(freeCores), 1+rng.IntN(2))
		}
		if cores > 0 {
			web.Cpu = structs.AllocatedCpuResources{CpuShares: int64(1000 * cores), ReservedCores: slices.Clone(freeCores[:cores])}
		}
		switch port := 8000 + rng.IntN(6); rng.IntN(4) {
		case 0, 1:
			withPorts(alloc, rng.IntN(3) == 0, networks[rng.IntN(2)], port)
		case 2:
			web.Networks = structs.Networks{{Device: "eth0", IP: "192.168.0.100", MBits: 100 * rng.IntN(5),
				ReservedPorts: []structs.Port{{Label: "x", Value: port}}}}
		}
		if rng.IntN(10) == 0 {
			alloc.DesiredStatus = structs.AllocDesiredStatusStop
		}
		if fit, _, _, _ := structs.AllocsFit(node, append(slices.Clone(existing), alloc), nil, true); fit {
			existing = append(existing, alloc)
			freeGPUs[model], freeCores = freeGPUs[model][gpus:], freeCores[cores:]
		}
	}

	ask := &structs.Resources{CPU: 100 * (1 + rng.IntN(35)), MemoryMB: 128 * (1 + rng.IntN(50))}
	if rng.IntN(4) == 0 {
		ask.CPU, ask.Cores = 0, 1+rng.IntN(3)
	}
	if rng.IntN(2) == 0 {
		request := &structs.RequestedDevice{Name: []string{"gpu", "acme/gpu/a"}[rng.IntN(2)], Count: uint64(1 + rng.IntN(3))}
		if request.Name == "gpu" && rng.IntN(2) == 0 {
			request.MixedModels, request.Count = true, request.Count+2
		}
		if rng.IntN(4) == 0 {
			request.Constraints = structs.Constraints{{LTarget: "${device.ids}", RTarget: "a-0,a-1,a-2,b-0,b-2", Operand: structs.ConstraintSetContains}}
		}
		ask.Devices = []*structs.RequestedDevice{request}
	}
	group := &structs.TaskGroup{Name: "web", EphemeralDisk: &structs.EphemeralDisk{SizeMB: 1000 * (1 + rng.IntN(40))},
		Tasks: []*structs.Task{{Name: "web", Resources: ask}}}
	switch first := rng.IntN(6); rng.IntN(4) {
	case 0:
		ask.Networks = structs.Networks{{MBits: 100 * rng.IntN(9), ReservedPorts: []structs.Port{{Label: "http", Value: 8000 + first}}}}
	case 1, 2:
		network := &structs.NetworkResource{Mode: "host"}
		for i := range 1 + rng.IntN(2) {
			network.ReservedPorts = append(network.ReservedPorts, structs.Port{Label: fmt.Sprint("p", i),
				Value: 8000 + (first+i)%6, HostNetwork: networks[rng.IntN(2)]})
		}
		group.Networks = structs.Networks{network}
	}
	return node, existing, group
}
