// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// placingPriority is the priority of the job that is placed in these tests. Work
// of a priority up to 80 may go for it.
const placingPriority = 90

// newPreemptor returns a preemptor for a job of placingPriority that looks at the
// allocations of node.
func newPreemptor(t *testing.T, node *structs.Node, existing ...*structs.Allocation) (*Preemptor, *EvalContext) {
	t.Helper()
	_, ctx := testContext(t)
	p := NewPreemptor(placingPriority, ctx, &structs.NamespacedID{ID: "placing", Namespace: "default"})
	p.SetNode(node)
	p.SetCandidates(existing)
	return p, ctx
}

// createIndexes returns the sorted create indexes of allocations: their names here.
func createIndexes(allocs []*structs.Allocation) []uint64 {
	out := []uint64{}
	for _, alloc := range allocs {
		out = append(out, alloc.CreateIndex)
	}
	slices.Sort(out)
	return out
}

// numbered returns a running allocation with the create index.
func numbered(node *structs.Node, index uint64, priority int, cpu, memory, disk int64) *structs.Allocation {
	alloc := runningAlloc(node, mock.Job(), priority, cpu)
	alloc.CreateIndex = index
	alloc.AllocatedResources.Tasks["web"].Memory.MemoryMB = memory
	alloc.AllocatedResources.Shared.DiskMB = disk
	return alloc
}

func askFor(cpu, memory, disk int64) *structs.AllocatedResources {
	return &structs.AllocatedResources{
		Tasks: map[string]*structs.AllocatedTaskResources{"web": {
			Cpu:    structs.AllocatedCpuResources{CpuShares: cpu},
			Memory: structs.AllocatedMemoryResources{MemoryMB: memory},
		}},
		Shared: structs.AllocatedSharedResources{DiskMB: disk},
	}
}

// randomNode returns a node with GPUs of one model and allocations that fit on it,
// of priorities on both sides of the limit.
func randomNode(rng *rand.Rand, gpus int) (*structs.Node, []*structs.Allocation) {
	node := modelNode("a", gpus)
	device := node.NodeResources.Devices[0]
	freeGPUs := make([]string, 0, gpus)
	for _, instance := range device.Instances {
		freeGPUs = append(freeGPUs, instance.ID)
	}
	priorities := []int{1, 10, 20, 50, 79, 80, 81, 85, 90, 100}
	var allocs []*structs.Allocation
	for i := range 12 {
		alloc := numbered(node, uint64(100+i), priorities[rng.IntN(len(priorities))],
			int64(100*(1+rng.IntN(12))), int64(128*(1+rng.IntN(16))), int64(1000*rng.IntN(20)))
		if n := rng.IntN(3); n > 0 && n <= len(freeGPUs) {
			alloc.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{{
				Vendor: device.Vendor, Type: device.Type, Name: device.Name, DeviceIDs: slices.Clone(freeGPUs[:n]),
			}}
			freeGPUs = freeGPUs[n:]
		}
		if fit, _, _, _ := structs.AllocsFit(node, append(slices.Clone(allocs), alloc), nil, true); fit {
			allocs = append(allocs, alloc)
		}
	}
	return node, allocs
}

// rankGroup ranks node for a group with one task.
func rankGroup(t *testing.T, node *structs.Node, existing []*structs.Allocation, ask *structs.Resources, disk int, evict bool) *RankedNode {
	t.Helper()
	state, ctx := testContext(t)
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 50, node.Copy()))
	for _, alloc := range existing {
		// One index for each: the store sets it as the create index
		must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, alloc.CreateIndex, []*structs.Allocation{alloc.Copy()}))
	}
	stored, err := state.NodeByID(nil, node.ID)
	must.NoError(t, err)
	job := mock.Job()
	job.Priority = placingPriority
	iter := NewBinPackIterator(ctx, NewStaticRankIterator(ctx, []*RankedNode{{Node: stored}}), evict, job.Priority)
	iter.SetJob(job)
	iter.SetTaskGroup(&structs.TaskGroup{
		Name: "web", EphemeralDisk: &structs.EphemeralDisk{SizeMB: disk},
		Tasks: []*structs.Task{{Name: "web", Resources: ask}},
	})
	return iter.Next()
}

// placedOn is the allocation of an option of rankGroup, as the plan has it.
func placedOn(option *RankedNode, disk int) *structs.Allocation {
	return &structs.Allocation{ID: "placed", AllocatedResources: &structs.AllocatedResources{
		Tasks:  option.TaskResources,
		Shared: structs.AllocatedSharedResources{DiskMB: int64(disk)},
	}}
}

// TestPreemption_Properties: on random nodes the victims have a priority at least
// 10 lower, none is named twice and none could stay, the fit check of the plan applier
// accepts the node without them, the same ones are chosen each time, and there are none
// only when the node has no room without all that may go. Half of the allocations have a
// port and bandwidth, and some have cores.
func TestPreemption_Properties(t *testing.T) {
	ci.Parallel(t)

	preempted, refused := 0, 0
	for seed := range uint64(300) {
		rng := rand.New(rand.NewPCG(seed, 3))
		node, existing := randomNode(rng, 4)
		for i, alloc := range existing[:len(existing)/2] {
			alloc.AllocatedResources.Tasks["web"].Networks = structs.Networks{{Device: "eth0", IP: "192.168.0.100",
				MBits: 100 * rng.IntN(3), ReservedPorts: []structs.Port{{Label: "http", Value: 8000 + i}}}}
		}
		node.NodeResources.Cpu.TotalCpuCores = 4
		node.NodeResources.Cpu.ReservableCpuCores = []uint16{0, 1, 2}
		for i, core := range rng.Perm(3)[:min(len(existing), rng.IntN(4))] {
			existing[i].AllocatedResources.Tasks["web"].Cpu.ReservedCores = []uint16{uint16(core)}
		}
		disk := 1000 * (1 + rng.IntN(60))
		ask := &structs.Resources{CPU: 100 * (1 + rng.IntN(35)), MemoryMB: 128 * (1 + rng.IntN(56))}
		if rng.IntN(3) == 0 {
			ask.CPU, ask.Cores = 0, 1+rng.IntN(3)
		}
		if rng.IntN(2) == 0 {
			ask.Devices = []*structs.RequestedDevice{{Name: "gpu", Count: uint64(1 + rng.IntN(4))}}
		}
		if rng.IntN(2) == 0 {
			ask.Networks = structs.Networks{{MBits: 100 * rng.IntN(8), ReservedPorts: []structs.Port{{Label: "http", Value: 8000 + rng.IntN(6)}}}}
		}
		info := fmt.Sprintf("seed %d", seed)

		option := rankGroup(t, node, existing, ask, disk, true)
		if option == nil {
			refused++
			stays := slices.DeleteFunc(slices.Clone(existing), func(a *structs.Allocation) bool { return placingPriority-a.Job.Priority >= 10 })
			must.Nil(t, rankGroup(t, node, stays, ask, disk, false), must.Sprint(info, ": the node has room without what may go"))
			continue
		}

		seen := map[string]bool{}
		for _, victim := range option.PreemptedAllocs {
			must.LessEq(t, 80, victim.Job.Priority, must.Sprint(info))
			must.False(t, seen[victim.ID], must.Sprint(info, ": a victim is named twice"))
			seen[victim.ID] = true
			others := slices.DeleteFunc(slices.Clone(option.PreemptedAllocs), func(a *structs.Allocation) bool { return a.ID == victim.ID })
			must.Nil(t, rankGroup(t, node, structs.RemoveAllocs(slices.Clone(existing), others), ask, disk, false),
				must.Sprintf("%s: %d of %v could stay", info, victim.CreateIndex, createIndexes(option.PreemptedAllocs)))
		}
		after := append(structs.RemoveAllocs(slices.Clone(existing), option.PreemptedAllocs), placedOn(option, disk))
		fit, dimension, _, err := structs.AllocsFit(node, after, nil, true)
		must.NoError(t, err)
		must.True(t, fit, must.Sprint(info, ": the applier refuses the node: ", dimension))
		if len(option.PreemptedAllocs) == 0 {
			continue
		}

		preempted++
		for range 3 {
			rng.Shuffle(len(existing), func(i, j int) { existing[i], existing[j] = existing[j], existing[i] })
			again := rankGroup(t, node, existing, ask, disk, true)
			must.NotNil(t, again, must.Sprint(info))
			must.Eq(t, createIndexes(option.PreemptedAllocs), createIndexes(again.PreemptedAllocs), must.Sprint(info, ": other victims"))
		}
	}
	// The seeds have to reach both cases
	must.Greater(t, 50, preempted)
	must.Greater(t, 10, refused)
}

// TestPreemption_PriorityDelta: "at least 10 lower", for each of the three things
// that can be missing. 80 goes for 90, 81 does not.
func TestPreemption_PriorityDelta(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		priority int
		goes     bool
	}{{1, true}, {79, true}, {80, true}, {81, false}, {90, false}, {100, false}} {
		t.Run(fmt.Sprint(tc.priority), func(t *testing.T) {
			node := modelNode("a", 1)
			alloc := numbered(node, 100, tc.priority, 3000, 64, 0)
			web := alloc.AllocatedResources.Tasks["web"]
			web.Networks = []*structs.NetworkResource{{
				Device: "eth0", IP: "192.168.0.100", MBits: 10, ReservedPorts: []structs.Port{{Label: "http", Value: 80}},
			}}
			web.Devices = []*structs.AllocatedDeviceResource{{Vendor: "acme", Type: "gpu", Name: "a", DeviceIDs: []string{"a-0"}}}
			p, ctx := newPreemptor(t, node, alloc)

			index := structs.NewNetworkIndex()
			must.NoError(t, index.SetNode(node))
			index.AddAllocs([]*structs.Allocation{alloc})
			devices := newDeviceAllocator(ctx, node)
			devices.AddAllocs([]*structs.Allocation{alloc})
			for what, victims := range map[string][]*structs.Allocation{
				"group": p.PreemptForTaskGroup(askFor(2000, 64, 0)),
				"network": p.PreemptForNetwork(&structs.NetworkResource{
					ReservedPorts: []structs.Port{{Label: "http", Value: 80}}}, index),
				"device": p.PreemptForDevice(&structs.RequestedDevice{Name: "gpu", Count: 1}, devices),
			} {
				must.Eq(t, tc.goes, len(victims) == 1, must.Sprint(what))
			}
		})
	}
}

// TestPreemption_DocumentedExample is the example of the documentation: webapp of
// priority 75 asks for 2 GB of memory and 1 GB of disk. a1 and a2 have 1 GB of
// memory together, so one of batch-analytics has to go too; a4 and a5 are equal
// and the newer one goes. cache is only 5 lower.
func TestPreemption_DocumentedExample(t *testing.T) {
	ci.Parallel(t)

	node := mock.Node()
	node.ReservedResources, node.Reserved = nil, nil
	node.NodeResources.Cpu.CpuShares = 4000
	node.NodeResources.Memory.MemoryMB = 5120
	node.NodeResources.Disk.DiskMB = 2560
	existing := []*structs.Allocation{
		numbered(node, 101, 20, 1, 512, 800),    // a1
		numbered(node, 102, 20, 1, 512, 200),    // a2
		numbered(node, 105, 50, 500, 1024, 500), // a4
		numbered(node, 104, 50, 500, 1024, 500), // a5
		numbered(node, 106, 70, 1000, 2048, 500),
	}
	_, ctx := testContext(t)
	p := NewPreemptor(75, ctx, &structs.NamespacedID{ID: "webapp", Namespace: "default"})
	p.SetNode(node)
	p.SetCandidates(existing)
	must.Eq(t, []uint64{101, 102, 105}, createIndexes(p.PreemptForTaskGroup(askFor(100, 2048, 1024))))
}

// TestPreemption_Distance: sqrt(sum(((ask - used) / ask)^2)), a dimension that is
// not asked for counts 0, and 50 * (n + 1 - max_parallel) from n = max_parallel on.
func TestPreemption_Distance(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name                string
		ask, used           *structs.AllocatedResources
		maxParallel, before int
		want                float64
	}{
		{name: "the same", ask: askFor(1000, 1000, 1000), used: askFor(1000, 1000, 1000), want: 0},
		{name: "half of each", ask: askFor(1000, 1000, 1000), used: askFor(500, 500, 500), want: math.Sqrt(0.75)},
		{name: "twice one", ask: askFor(1000, 1000, 1000), used: askFor(2000, 1000, 1000), want: 1},
		{name: "3 4 5", ask: askFor(1000, 1000, 0), used: askFor(700, 600, 5000), want: 0.5},
		{name: "nothing asked", ask: askFor(0, 0, 0), used: askFor(700, 600, 5000), want: 0},
		{name: "no max_parallel", ask: askFor(1000, 0, 0), used: askFor(1000, 0, 0), before: 5, want: 0},
		{name: "below max_parallel", ask: askFor(1000, 0, 0), used: askFor(1000, 0, 0), maxParallel: 2, before: 1, want: 0},
		{name: "at max_parallel", ask: askFor(1000, 0, 0), used: askFor(1000, 0, 0), maxParallel: 2, before: 2, want: 50},
		{name: "one above", ask: askFor(1000, 0, 0), used: askFor(500, 0, 0), maxParallel: 2, before: 3, want: 100.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scoreForTaskGroup(tc.ask.Comparable(), tc.used.Comparable(), tc.maxParallel, tc.before)
			must.InDelta(t, tc.want, got, 1e-9)
		})
	}
}

// TestPreemption_Minimal: no victim could stay. One of 1000 MHz is enough on its own;
// the one of 300 goes with it only because its priority is lower.
func TestPreemption_Minimal(t *testing.T) {
	ci.Parallel(t)

	node := mock.Node() // 3900 MHz to give
	p, _ := newPreemptor(t, node,
		numbered(node, 100, 10, 300, 64, 0),
		numbered(node, 101, 20, 1000, 64, 0),
		numbered(node, 102, 90, 2600, 64, 0))
	must.Eq(t, []uint64{101}, createIndexes(p.PreemptForTaskGroup(askFor(1000, 64, 0))))
}

// TestPreemption_MinimalRandom is TestPreemption_Minimal for random nodes.
func TestPreemption_MinimalRandom(t *testing.T) {
	ci.Parallel(t)

	preempted, more := 0, 0
	first := ""
	for seed := range uint64(500) {
		rng := rand.New(rand.NewPCG(seed, 4))
		node, existing := randomNode(rng, 0)
		ask := askFor(int64(100*(1+rng.IntN(35))), int64(128*(1+rng.IntN(56))), int64(1000*rng.IntN(60)))
		p, _ := newPreemptor(t, node, existing...)
		victims := p.PreemptForTaskGroup(ask)
		if len(victims) < 2 {
			continue
		}
		preempted++
		for i, victim := range victims {
			rest := structs.RemoveAllocs(slices.Clone(existing), slices.Delete(slices.Clone(victims), i, i+1))
			if fit, _, _, _ := structs.AllocsFit(node, append(rest, &structs.Allocation{AllocatedResources: ask}), nil, true); fit {
				more++
				if first == "" {
					first = fmt.Sprintf("seed %d: %d of %v could stay", seed, victim.CreateIndex, createIndexes(victims))
				}
				break
			}
		}
	}
	must.Greater(t, 50, preempted)
	must.Eq(t, 0, more, must.Sprintf("of %d preemptions with two victims or more; %s", preempted, first))
}

// TestPreemptForDevice_Minimal: 4 GPUs, one is free, 3 are asked for. The allocation
// with 2 is enough together with the free one.
func TestPreemptForDevice_Minimal(t *testing.T) {
	ci.Parallel(t)

	node := gpuNode(4)
	one, two := gpuAlloc(node, 10, "gpu-0"), gpuAlloc(node, 20, "gpu-1", "gpu-2")
	one.CreateIndex, two.CreateIndex = 100, 101
	p, ctx := newPreemptor(t, node, one, two)
	devices := newDeviceAllocator(ctx, node)
	devices.AddAllocs([]*structs.Allocation{one, two})
	must.Eq(t, []uint64{101}, createIndexes(p.PreemptForDevice(&structs.RequestedDevice{Name: "gpu", Count: 3}, devices)))
}

// TestPreemptForDevice_UsableInstances: only the instances that the request can use
// count. The newer allocation has one that is broken, or that the request does not
// want, so the older one has to go.
func TestPreemptForDevice_UsableInstances(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name   string
		broken bool
		ask    *structs.RequestedDevice
	}{
		{name: "a broken one", broken: true, ask: &structs.RequestedDevice{Name: "gpu", Count: 1}},
		{name: "another ID", ask: &structs.RequestedDevice{Name: "gpu", Count: 1, Constraints: structs.Constraints{
			{LTarget: "${device.ids}", Operand: "set_contains", RTarget: "gpu-0"},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := gpuNode(2)
			node.NodeResources.Devices[0].Instances[1].Healthy = !tc.broken
			older, newer := gpuAlloc(node, 10, "gpu-0"), gpuAlloc(node, 10, "gpu-1")
			older.CreateIndex, newer.CreateIndex = 100, 101
			option := rankGroup(t, node, []*structs.Allocation{older, newer},
				&structs.Resources{CPU: 100, MemoryMB: 64, Devices: []*structs.RequestedDevice{tc.ask}}, 10, true)
			must.NotNil(t, option, must.Sprint("the node is refused"))
			must.Eq(t, []uint64{100}, createIndexes(option.PreemptedAllocs))
		})
	}
}

// TestPreemption_MaxParallelInOnePass: migrate.max_parallel of the group of a is 1.
// After the first victim of a, one of b costs 0 and another one of a 50. All have the
// same size and priority.
func TestPreemption_MaxParallelInOnePass(t *testing.T) {
	ci.Parallel(t)

	node := mock.Node() // 3900 MHz to give, and 1000 MBits
	a, b := mock.Job(), mock.Job()
	var existing []*structs.Allocation
	for i, job := range []*structs.Job{b, b, a, a} {
		job.TaskGroups[0].Migrate = &structs.MigrateStrategy{MaxParallel: 1}
		alloc := runningAlloc(node, job, 10, 900)
		alloc.CreateIndex = uint64(100 + i)
		alloc.AllocatedResources.Tasks["web"].Networks = structs.Networks{{Device: "eth0", IP: "192.168.0.100", MBits: 250,
			ReservedPorts: []structs.Port{{Label: "http", Value: 8000 + i}}}}
		existing = append(existing, alloc)
	}
	index := structs.NewNetworkIndex()
	must.NoError(t, index.SetNode(node))
	index.AddAllocs(existing)
	port := []structs.Port{{Label: "http", Value: 8003}} // that of an allocation of a

	for name, tc := range map[string]struct {
		chosen  []*structs.Allocation
		preempt func(p *Preemptor) []*structs.Allocation
	}{
		"CPU": {preempt: func(p *Preemptor) []*structs.Allocation {
			return p.PreemptForTaskGroup(askFor(2000, 64, 0)) // 300 are free: two have to go
		}},
		"bandwidth": {preempt: func(p *Preemptor) []*structs.Allocation {
			return p.PreemptForNetwork(&structs.NetworkResource{MBits: 500}, index)
		}},
		"a port and bandwidth": {preempt: func(p *Preemptor) []*structs.Allocation {
			return p.PreemptForNetwork(&structs.NetworkResource{MBits: 500, ReservedPorts: port}, index)
		}},
		"one of an earlier step": {chosen: existing[3:], preempt: func(p *Preemptor) []*structs.Allocation {
			p.SetCandidates(existing[:3])
			return append(p.PreemptForTaskGroup(askFor(2000, 64, 0)), existing[3])
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := newPreemptor(t, node, existing...)
			p.chosen = tc.chosen
			victims := tc.preempt(p)
			must.Len(t, 2, victims)
			must.NotEq(t, victims[0].JobID, victims[1].JobID, must.Sprint("both victims are of one group"))
		})
	}
}

// TestPreemption_MaxParallelInOnePlan: a system job needs the room of one allocation on
// each of 6 nodes, which have one of a and one of b, equal but for their age. Their
// migrate.max_parallel is 1, so the victims are of both groups in turn.
func TestPreemption_MaxParallelInOnePlan(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	must.NoError(t, h.State.SchedulerSetConfig(h.NextIndex(), &structs.SchedulerConfiguration{
		PreemptionConfig: structs.PreemptionConfig{SystemSchedulerEnabled: true}}))
	a, b := mock.Job(), mock.Job()
	groupOf := make(map[string]string)
	for range 6 {
		node := mock.Node()
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
		for _, job := range []*structs.Job{b, a} {
			job.TaskGroups[0].Migrate = &structs.MigrateStrategy{MaxParallel: 1}
			alloc := runningAlloc(node, job, 10, 1900)
			groupOf[alloc.ID] = job.ID
			must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{alloc}))
		}
	}
	job := mock.SystemJob()
	job.Priority, job.Constraints = placingPriority, nil
	job.TaskGroups[0].Networks = nil
	job.TaskGroups[0].Tasks[0].Resources = &structs.Resources{CPU: 1000, MemoryMB: 64}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	eval := mock.Eval()
	eval.JobID, eval.Type, eval.Priority, eval.TriggeredBy = job.ID, job.Type, job.Priority, structs.EvalTriggerJobRegister
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(t, h.Process(NewSystemScheduler, eval))

	must.Len(t, 1, h.Plans)
	victims := make(map[string]int)
	for _, allocs := range h.Plans[0].NodePreemptions {
		for _, alloc := range allocs {
			victims[groupOf[alloc.ID]]++
		}
	}
	must.Eq(t, map[string]int{a.ID: 3, b.ID: 3}, victims)
	for _, filler := range []*structs.Job{a, b} {
		must.Eq(t, victims[filler.ID], h.Plans[0].NumPreempted(filler.NamespacedID(), "web"))
	}
}

// TestPreemption_StoppingFirst: an allocation that the servers have stopped, and whose
// client has not reported the end yet, gives its room back in any case. No running one
// has to go for the same room, whatever its priority. Of a priority that is too close,
// also a stopped one is left alone.
func TestPreemption_StoppingFirst(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name     string
		priority int
		ask      *structs.Resources
		want     []uint64
	}{
		{name: "CPU", priority: 10, ask: &structs.Resources{CPU: 1500, MemoryMB: 64}, want: []uint64{100}},
		{name: "of a higher priority", priority: 80, ask: &structs.Resources{CPU: 1500, MemoryMB: 64}, want: []uint64{100}},
		{name: "of a priority too close", priority: 81, ask: &structs.Resources{CPU: 1500, MemoryMB: 64}, want: []uint64{101}},
		{name: "a device", priority: 80, ask: &structs.Resources{CPU: 10, MemoryMB: 64,
			Devices: []*structs.RequestedDevice{{Name: "gpu", Count: 1}}}, want: []uint64{100}},
		{name: "bandwidth", priority: 80, ask: &structs.Resources{CPU: 10, MemoryMB: 64,
			Networks: structs.Networks{{MBits: 400}}}, want: []uint64{100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := gpuNode(2) // 3900 MHz to give, and 1000 MBits
			stopping, running := gpuAlloc(node, tc.priority, "gpu-0"), gpuAlloc(node, 10, "gpu-1")
			stopping.CreateIndex, running.CreateIndex = 100, 101
			for _, alloc := range []*structs.Allocation{stopping, running} {
				web := alloc.AllocatedResources.Tasks["web"]
				web.Cpu.CpuShares = 1900
				web.Networks = structs.Networks{{Device: "eth0", IP: "192.168.0.100", MBits: 500}}
			}
			stopping.DesiredStatus = structs.AllocDesiredStatusStop
			option := rankGroup(t, node, []*structs.Allocation{stopping, running}, tc.ask, 10, true)
			must.NotNil(t, option)
			must.Eq(t, tc.want, createIndexes(option.PreemptedAllocs))
		})
	}
}

// TestPreemptForDevice_StoppingModel: of two models, the one goes whose allocation the
// servers have stopped.
func TestPreemptForDevice_StoppingModel(t *testing.T) {
	ci.Parallel(t)

	node := twoModelNode()
	var existing []*structs.Allocation
	for i, model := range node.NodeResources.Devices {
		alloc := numbered(node, uint64(100+i), 10+10*i, 100, 64, 0)
		alloc.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{{
			Vendor: model.Vendor, Type: model.Type, Name: model.Name,
			DeviceIDs: []string{model.Instances[0].ID, model.Instances[1].ID},
		}}
		existing = append(existing, alloc)
	}
	existing[1].DesiredStatus = structs.AllocDesiredStatusStop
	p, ctx := newPreemptor(t, node, existing...)
	devices := newDeviceAllocator(ctx, node)
	devices.AddAllocs(existing)
	must.Eq(t, []uint64{101}, createIndexes(p.PreemptForDevice(&structs.RequestedDevice{Name: "nvidia/gpu", Count: 1}, devices)))
}

// TestPreemptForDevice_MixedModelsUsable: a broken instance does not count for a request
// over several models either. 101 has the broken one, so 100 has to go beside 102.
func TestPreemptForDevice_MixedModelsUsable(t *testing.T) {
	ci.Parallel(t)

	node := twoModelNode()
	a, b := node.NodeResources.Devices[0], node.NodeResources.Devices[1]
	b.Instances[1].Healthy = false
	holds := func(index uint64, model *structs.NodeDeviceResource, instances ...*structs.NodeDevice) *structs.Allocation {
		alloc := numbered(node, index, 10, 100, 64, 0)
		device := &structs.AllocatedDeviceResource{Vendor: model.Vendor, Type: model.Type, Name: model.Name}
		for _, instance := range instances {
			device.DeviceIDs = append(device.DeviceIDs, instance.ID)
		}
		alloc.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{device}
		return alloc
	}
	existing := []*structs.Allocation{holds(100, b, b.Instances[0]), holds(101, b, b.Instances[1]), holds(102, a, a.Instances...)}
	p, ctx := newPreemptor(t, node, existing...)
	devices := newDeviceAllocator(ctx, node)
	devices.AddAllocs(existing)
	must.Eq(t, []uint64{100, 102}, createIndexes(p.PreemptForDevice(
		&structs.RequestedDevice{Name: "nvidia/gpu", Count: 3, MixedModels: true}, devices)))
}

// TestPreemptForDevice_MixedModelsFree: the request takes 4 instances of any model. The
// allocations use all 4 of a, and 2 of b are free. The one of the lowest priority has 2,
// so the others can stay, also when all have the same priority.
func TestPreemptForDevice_MixedModelsFree(t *testing.T) {
	ci.Parallel(t)

	for name, priority := range map[string]int{"higher priority": 50, "same priority": 10} {
		t.Run(name, func(t *testing.T) {
			node := modelNode("a", 4, "b", 2)
			holds := func(index uint64, priority int, ids ...string) *structs.Allocation {
				alloc := numbered(node, index, priority, 100, 64, 0)
				alloc.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{{
					Vendor: "acme", Type: "gpu", Name: "a", DeviceIDs: ids}}
				return alloc
			}
			option := rankGroup(t, node, []*structs.Allocation{holds(102, 10, "a-2", "a-3"), holds(100, priority, "a-0"), holds(101, priority, "a-1")},
				&structs.Resources{CPU: 100, MemoryMB: 64, Devices: []*structs.RequestedDevice{{Name: "gpu", Count: 4, MixedModels: true}}}, 10, true)
			must.NotNil(t, option)
			must.Eq(t, []uint64{102}, createIndexes(option.PreemptedAllocs))
		})
	}
}

// TestPreemption_MinimalOverSteps: the victims for a GPU are chosen before those for the
// CPU. The older allocation has a GPU and enough MHz, so it is enough alone.
func TestPreemption_MinimalOverSteps(t *testing.T) {
	ci.Parallel(t)

	node := gpuNode(2) // 3900 MHz to give
	older, newer := gpuAlloc(node, 10, "gpu-0"), gpuAlloc(node, 10, "gpu-1")
	older.CreateIndex, newer.CreateIndex = 100, 101
	older.AllocatedResources.Tasks["web"].Cpu.CpuShares = 3000
	option := rankGroup(t, node, []*structs.Allocation{older, newer}, &structs.Resources{CPU: 2000, MemoryMB: 64,
		Devices: []*structs.RequestedDevice{{Name: "gpu", Count: 1}}}, 10, true)
	must.NotNil(t, option)
	must.Eq(t, []uint64{100}, createIndexes(option.PreemptedAllocs))
}

// TestPreemption_Cores: work of a lower priority that has the cores goes too, and no more
// of it than needed.
func TestPreemption_Cores(t *testing.T) {
	ci.Parallel(t)

	node := mock.Node() // 1000 MHz for each core, 3900 to give
	node.NodeResources.Cpu.TotalCpuCores = 4
	node.NodeResources.Cpu.ReservableCpuCores = []uint16{0, 1, 2, 3}
	node.ReservedResources.Cpu.ReservedCpuCores = []uint16{3}
	withCores := func(index uint64, priority int, cores ...uint16) *structs.Allocation {
		alloc := numbered(node, index, priority, int64(1000*len(cores)), 64, 0)
		alloc.AllocatedResources.Tasks["web"].Cpu.ReservedCores = cores
		return alloc
	}
	for _, tc := range []struct {
		name     string
		existing []*structs.Allocation
		cores    int
		want     []uint64 // nil when the node is refused
	}{
		{name: "a free one", existing: []*structs.Allocation{withCores(100, 10, 0, 1)}, cores: 1, want: []uint64{}},
		{name: "all of one", existing: []*structs.Allocation{withCores(100, 10, 0, 1, 2)}, cores: 1, want: []uint64{100}},
		{name: "one and a free one", existing: []*structs.Allocation{withCores(100, 10, 0), withCores(101, 10, 1)}, cores: 2, want: []uint64{101}},
		{name: "the lowest priority", existing: []*structs.Allocation{withCores(100, 10, 0), withCores(101, 20, 1), withCores(102, 20, 2)}, cores: 1, want: []uint64{100}},
		{name: "one that is enough", existing: []*structs.Allocation{withCores(100, 10, 0), withCores(101, 20, 1, 2)}, cores: 2, want: []uint64{101}},
		{name: "too close a priority", existing: []*structs.Allocation{withCores(100, 81, 0, 1), withCores(101, 10, 2)}, cores: 2},
		{name: "a core of the host", existing: []*structs.Allocation{withCores(100, 10, 0, 1, 2)}, cores: 4},
		{name: "none has cores", existing: []*structs.Allocation{numbered(node, 100, 10, 3900, 64, 0)}, cores: 1, want: []uint64{100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			option := rankGroup(t, node, tc.existing, &structs.Resources{Cores: tc.cores, MemoryMB: 64}, 10, true)
			if tc.want == nil {
				must.Nil(t, option)
				return
			}
			must.NotNil(t, option, must.Sprint("the node is refused"))
			must.Eq(t, tc.want, createIndexes(option.PreemptedAllocs))
			must.Len(t, tc.cores, option.TaskResources["web"].Cpu.ReservedCores)
		})
	}
}

// portsNode returns a node with the host networks default on eth0 and public on eth1.
func portsNode() *structs.Node {
	node := mock.Node()
	node.NodeResources.Networks = append(node.NodeResources.Networks,
		&structs.NetworkResource{Mode: "host", Device: "eth1", CIDR: "10.0.0.1/32", MBits: 1000})
	node.NodeResources.NodeNetworks = append(node.NodeResources.NodeNetworks, &structs.NodeNetworkResource{
		Mode: "host", Device: "eth1", Speed: 1000,
		Addresses: []structs.NodeNetworkAddress{{Alias: "public", Address: "10.0.0.1", Family: structs.NodeNetworkAF_IPv4}},
	})
	return node
}

// withPorts gives an allocation ports of the network of its group.
func withPorts(alloc *structs.Allocation, dynamic bool, network string, ports ...int) *structs.Allocation {
	ip := map[string]string{"default": "192.168.0.100", "public": "10.0.0.1"}[network]
	nw := &structs.NetworkResource{Mode: "host", IP: ip}
	for _, value := range ports {
		port := structs.Port{Label: fmt.Sprintf("p%d", value), Value: value, HostNetwork: network}
		if dynamic {
			nw.DynamicPorts = append(nw.DynamicPorts, port)
		} else {
			nw.ReservedPorts = append(nw.ReservedPorts, port)
		}
		alloc.AllocatedResources.Shared.Ports = append(alloc.AllocatedResources.Shared.Ports,
			structs.AllocatedPortMapping{Label: port.Label, Value: value, HostIP: ip})
	}
	alloc.AllocatedResources.Shared.Networks = structs.Networks{nw}
	return alloc
}

// TestPreemptForNetwork_Holders: the holder of each static port has to go, once, and
// nobody else.
func TestPreemptForNetwork_Holders(t *testing.T) {
	ci.Parallel(t)

	onTask := func(alloc *structs.Allocation, mbits int, ports ...int) *structs.Allocation {
		nw := &structs.NetworkResource{Device: "eth0", IP: "192.168.0.100", MBits: mbits}
		for _, value := range ports {
			nw.ReservedPorts = append(nw.ReservedPorts, structs.Port{Label: fmt.Sprintf("p%d", value), Value: value})
		}
		alloc.AllocatedResources.Tasks["web"].Networks = structs.Networks{nw}
		return alloc
	}
	static := func(network string, values ...int) *structs.NetworkResource {
		ask := &structs.NetworkResource{Mode: "host"}
		for _, value := range values {
			ask.ReservedPorts = append(ask.ReservedPorts, structs.Port{Label: fmt.Sprintf("p%d", value), Value: value, HostNetwork: network})
		}
		return ask
	}

	for _, tc := range []struct {
		name     string
		existing func(alloc func(index uint64) *structs.Allocation) []*structs.Allocation
		ask      *structs.NetworkResource
		task     bool // the ask is that of a task
		want     []uint64
	}{
		{
			name: "one port",
			existing: func(alloc func(uint64) *structs.Allocation) []*structs.Allocation {
				return []*structs.Allocation{withPorts(alloc(100), false, "default", 80), withPorts(alloc(101), false, "default", 81)}
			},
			ask: static("default", 80), want: []uint64{100},
		},
		{
			name: "two ports of two allocations",
			existing: func(alloc func(uint64) *structs.Allocation) []*structs.Allocation {
				return []*structs.Allocation{withPorts(alloc(100), false, "default", 80), withPorts(alloc(101), false, "default", 443)}
			},
			ask: static("default", 80, 443), want: []uint64{100, 101},
		},
		{
			name: "bandwidth of a task",
			existing: func(alloc func(uint64) *structs.Allocation) []*structs.Allocation {
				return []*structs.Allocation{onTask(alloc(100), 300), onTask(alloc(101), 600)}
			},
			ask: &structs.NetworkResource{MBits: 600}, task: true, want: []uint64{101},
		},
		{
			name: "two ports of one allocation",
			existing: func(alloc func(uint64) *structs.Allocation) []*structs.Allocation {
				return []*structs.Allocation{withPorts(alloc(100), false, "default", 80, 443)}
			},
			ask: static("default", 80, 443), want: []uint64{100},
		},
		{
			// The oldest holder of the number is found, whatever its host network
			name: "the port on another host network",
			existing: func(alloc func(uint64) *structs.Allocation) []*structs.Allocation {
				return []*structs.Allocation{withPorts(alloc(100), false, "public", 80), withPorts(alloc(101), false, "default", 80)}
			},
			ask: static("default", 80), want: []uint64{101},
		},
		{
			// 20000 is in the range of the dynamic ports, and the holder got it from there
			name: "a dynamic port",
			existing: func(alloc func(uint64) *structs.Allocation) []*structs.Allocation {
				return []*structs.Allocation{withPorts(alloc(100), true, "default", 20000)}
			},
			ask: static("default", 20000), want: []uint64{100},
		},
		{
			// The networks of groups have no device, and come before eth0
			name: "the holder has it by its task",
			existing: func(alloc func(uint64) *structs.Allocation) []*structs.Allocation {
				return []*structs.Allocation{onTask(alloc(100), 0, 80), withPorts(alloc(101), false, "default", 81)}
			},
			ask: static("default", 80), want: []uint64{100},
		},
		{
			// 1000 MBits, all in use: the holder of the port gives 500 back
			name: "the port and the bandwidth",
			existing: func(alloc func(uint64) *structs.Allocation) []*structs.Allocation {
				return []*structs.Allocation{onTask(alloc(100), 500, 80), onTask(alloc(101), 500)}
			},
			ask:  &structs.NetworkResource{MBits: 400, ReservedPorts: []structs.Port{{Label: "p80", Value: 80}}},
			task: true, want: []uint64{100},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := portsNode()
			if tc.task {
				node.NodeResources.Networks = node.NodeResources.Networks[:1] // eth0 only, with 1000 MBits
			}
			existing := tc.existing(func(index uint64) *structs.Allocation { return numbered(node, index, 10, 100, 64, 0) })
			index := structs.NewNetworkIndex()
			must.NoError(t, index.SetNode(node))
			index.AddAllocs(existing)
			assign := func(index *structs.NetworkIndex) error {
				if tc.task {
					_, err := index.AssignTaskNetwork(tc.ask.Copy())
					return err
				}
				_, err := index.AssignPorts(tc.ask.Copy())
				return err
			}
			must.Error(t, assign(index), must.Sprint("the node has room"))

			p, _ := newPreemptor(t, node, existing...)
			preempt := p.PreemptForPorts
			if tc.task {
				preempt = p.PreemptForNetwork
			}
			victims := preempt(tc.ask, index)
			must.Eq(t, tc.want, createIndexes(victims))
			without := structs.NewNetworkIndex()
			must.NoError(t, without.SetNode(node))
			without.AddAllocs(structs.RemoveAllocs(slices.Clone(existing), victims))
			must.NoError(t, assign(without))
		})
	}
}

// TestPreemptForPorts_TwoAddresses: a host network with two addresses needs the port on
// one of them, so the holder of the lower priority goes.
func TestPreemptForPorts_TwoAddresses(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name          string
		first, second int // the priorities of the holders
		want          []uint64
	}{
		{name: "the second is lower", first: 50, second: 20, want: []uint64{101}},
		{name: "the first is lower", first: 20, second: 50, want: []uint64{100}},
		{name: "the first stays", first: 85, second: 20, want: []uint64{101}},
		{name: "both stay", first: 85, second: 85, want: []uint64{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := portsNode()
			node.NodeResources.NodeNetworks[1].Addresses[0].Alias = "default" // 10.0.0.1
			existing := []*structs.Allocation{
				withPorts(numbered(node, 100, tc.first, 100, 64, 0), false, "default", 80),
				withPorts(numbered(node, 101, tc.second, 100, 64, 0), false, "public", 80),
			}
			index := structs.NewNetworkIndex()
			must.NoError(t, index.SetNode(node))
			index.AddAllocs(existing)
			p, _ := newPreemptor(t, node, existing...)
			must.Eq(t, tc.want, createIndexes(p.PreemptForPorts(&structs.NetworkResource{
				ReservedPorts: []structs.Port{{Label: "http", Value: 80, HostNetwork: "default"}}}, index)))
		})
	}
}

// TestPreemptForNetwork_Random: on random nodes the ask fits without the victims, not
// without any one of them, and there are none only when it does not fit without all that
// may go.
func TestPreemptForNetwork_Random(t *testing.T) {
	ci.Parallel(t)

	preempted, several, refused := 0, 0, 0
	for seed := range uint64(1000) {
		rng := rand.New(rand.NewPCG(seed, 5))
		task := seed%2 == 0
		node := portsNode()
		if rng.IntN(2) == 0 {
			node.NodeResources.NodeNetworks[1].Addresses[0].Alias = "default"
		}
		priorities := []int{10, 20, 50, 80, 85, 90}
		index := structs.NewNetworkIndex()
		must.NoError(t, index.SetNode(node))
		var existing []*structs.Allocation
		for i := range 8 {
			alloc := numbered(node, uint64(100+i), priorities[rng.IntN(len(priorities))], 100, 64, 0)
			var ports []int
			for _, port := range rng.Perm(5)[:rng.IntN(3)] {
				ports = append(ports, 20000+port)
			}
			if name := []string{"default", "public"}[rng.IntN(2)]; rng.IntN(2) == 0 {
				withPorts(alloc, rng.IntN(2) == 0, name, ports...)
			} else {
				device := node.NodeResources.Networks[rng.IntN(2)]
				network := &structs.NetworkResource{Device: device.Device, IP: strings.TrimSuffix(device.CIDR, "/32"), MBits: 100 * rng.IntN(6)}
				for _, port := range ports {
					network.ReservedPorts = append(network.ReservedPorts, structs.Port{Label: fmt.Sprint(port), Value: port})
				}
				alloc.AllocatedResources.Tasks["web"].Networks = structs.Networks{network}
			}
			without := index.Copy()
			if collide, _ := without.AddAllocs([]*structs.Allocation{alloc}); collide {
				continue // the port is taken
			}
			index = without
			existing = append(existing, alloc)
		}
		ask := &structs.NetworkResource{}
		for _, port := range rng.Perm(5)[:rng.IntN(4)] {
			ask.ReservedPorts = append(ask.ReservedPorts, structs.Port{Label: fmt.Sprint(port), Value: 20000 + port, HostNetwork: "default"})
		}
		if task {
			ask.MBits = 100 * rng.IntN(10)
		}
		fits := func(gone []*structs.Allocation) bool {
			index := structs.NewNetworkIndex()
			must.NoError(t, index.SetNode(node))
			index.AddAllocs(structs.RemoveAllocs(slices.Clone(existing), gone))
			var err error
			if task {
				_, err = index.AssignTaskNetwork(ask.Copy())
			} else {
				_, err = index.AssignPorts(ask.Copy())
			}
			return err == nil
		}
		if fits(nil) {
			continue
		}

		p, _ := newPreemptor(t, node, existing...)
		preempt := p.PreemptForPorts
		if task {
			preempt = p.PreemptForNetwork
		}
		victims := preempt(ask, index)
		info := must.Sprintf("seed %d: %v", seed, createIndexes(victims))
		if len(victims) == 0 {
			refused++
			must.False(t, fits(slices.DeleteFunc(slices.Clone(existing), func(a *structs.Allocation) bool {
				return placingPriority-a.Job.Priority < 10
			})), info)
			continue
		}
		preempted++
		if len(victims) > 1 {
			several++
		}
		must.MapLen(t, len(victims), idsOf(victims), info)
		must.True(t, fits(victims), info)
		for i, victim := range victims {
			must.LessEq(t, 80, victim.Job.Priority, info)
			must.False(t, fits(slices.Delete(slices.Clone(victims), i, i+1)), info)
		}
	}
	// The seeds have to reach all cases
	must.Greater(t, 50, preempted)
	must.Greater(t, 20, several)
	must.Greater(t, 50, refused)
}

// TestPreemptForNetwork_KeepsTheHolder: the second pass, which drops the victims that are
// not needed, looks at the bandwidth only. 100 has port 80 and 100 MBits, 101 has 900 MBits.
// Port 80 and 500 MBits need both: without 100 the port is taken, without 101 only 100
// MBits are free.
func TestPreemptForNetwork_KeepsTheHolder(t *testing.T) {
	ci.Parallel(t)

	node := mock.Node() // 1000 MBits
	holder, wide := numbered(node, 100, 10, 100, 64, 0), numbered(node, 101, 10, 100, 64, 0)
	holder.AllocatedResources.Tasks["web"].Networks = structs.Networks{{
		Device: "eth0", IP: "192.168.0.100", MBits: 100, ReservedPorts: []structs.Port{{Label: "http", Value: 80}}}}
	wide.AllocatedResources.Tasks["web"].Networks = structs.Networks{{Device: "eth0", IP: "192.168.0.100", MBits: 900}}
	for _, mbits := range []int{500, 200} {
		option := rankGroup(t, node, []*structs.Allocation{holder, wide}, &structs.Resources{CPU: 100, MemoryMB: 64,
			Networks: structs.Networks{{MBits: mbits, ReservedPorts: []structs.Port{{Label: "http", Value: 80}}}}}, 10, true)
		must.NotNil(t, option, must.Sprintf("%d MBits: the node is refused", mbits))
		must.Eq(t, []uint64{100, 101}, createIndexes(option.PreemptedAllocs))
	}
}
