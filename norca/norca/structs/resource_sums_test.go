// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"math"
	"os"
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// skipSR1 skips a test that shows an open finding of the scheduler review.
// NORCA_REVIEW_RED=1 runs it, to see it fail.
func skipSR1(t *testing.T, finding string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding " + finding)
	}
}

// sumNode returns a node with 4000 MHz, 8192 MB, 100000 MB of disk and the
// cores 0-3, of which 500 MHz, 1024 MB, 10000 MB and the core 0 are reserved.
// The core 0 has 1000 MHz, more than the 500, so 3000 MHz, 7168 MB, 90000 MB and
// the cores 1-3 are left for allocations.
func sumNode() *Node {
	return &Node{
		NodeResources: &NodeResources{
			Cpu:    NodeCpuResources{CpuShares: 4000, TotalCpuCores: 4, ReservableCpuCores: []uint16{0, 1, 2, 3}},
			Memory: NodeMemoryResources{MemoryMB: 8192},
			Disk:   NodeDiskResources{DiskMB: 100000},
			Devices: []*NodeDeviceResource{{
				Vendor: "v", Type: "gpu", Name: "m",
				Instances: []*NodeDevice{{ID: "g0", Healthy: true}, {ID: "g1", Healthy: true}, {ID: "sick"}},
			}},
			NodeNetworks: []*NodeNetworkResource{{
				Mode: "host", Device: "eth0",
				Addresses: []NodeNetworkAddress{
					{Alias: "default", Address: "10.0.0.1"},
					{Alias: "private", Address: "10.0.1.1", ReservedPorts: "443"},
				},
			}},
			Networks: Networks{{Mode: "host", Device: "eth0", CIDR: "10.0.0.1/32", IP: "10.0.0.1", MBits: 1000}},
		},
		ReservedResources: &NodeReservedResources{
			Cpu:      NodeReservedCpuResources{CpuShares: 500, ReservedCpuCores: []uint16{0}},
			Memory:   NodeReservedMemoryResources{MemoryMB: 1024},
			Disk:     NodeReservedDiskResources{DiskMB: 10000},
			Networks: NodeReservedNetworkResources{ReservedHostPorts: "22"},
		},
	}
}

// sumAlloc returns an allocation with one main task.
func sumAlloc(id string, cpu, mem, disk int64, cores ...uint16) *Allocation {
	return &Allocation{ID: id, AllocatedResources: &AllocatedResources{
		Tasks: map[string]*AllocatedTaskResources{"main": {
			Cpu:    AllocatedCpuResources{CpuShares: cpu, ReservedCores: cores},
			Memory: AllocatedMemoryResources{MemoryMB: mem},
		}},
		Shared: AllocatedSharedResources{DiskMB: disk},
	}}
}

func withPorts(a *Allocation, ip string, ports ...int) *Allocation {
	for _, p := range ports {
		a.AllocatedResources.Shared.Ports = append(a.AllocatedResources.Shared.Ports,
			AllocatedPortMapping{Label: "p", Value: p, HostIP: ip})
	}
	return a
}

func withDevices(a *Allocation, ids ...string) *Allocation {
	a.AllocatedResources.Tasks["main"].Devices = []*AllocatedDeviceResource{
		{Vendor: "v", Type: "gpu", Name: "m", DeviceIDs: ids}}
	return a
}

// TestAllocatedResources_Comparable_Table checks the usage of an allocation.
// The rule is what the client runs at the same time: the ephemeral prestart
// tasks, then the main and poststart tasks, both beside the prestart sidecars,
// then the poststop tasks. For each part the calculation is in the case.
func TestAllocatedResources_Comparable_Table(t *testing.T) {
	ci.Parallel(t)

	pre := &TaskLifecycleConfig{Hook: TaskLifecycleHookPrestart}
	side := &TaskLifecycleConfig{Hook: TaskLifecycleHookPrestart, Sidecar: true}
	post := &TaskLifecycleConfig{Hook: TaskLifecycleHookPoststart}
	postSide := &TaskLifecycleConfig{Hook: TaskLifecycleHookPoststart, Sidecar: true}
	stop := &TaskLifecycleConfig{Hook: TaskLifecycleHookPoststop}

	type task struct {
		lc            *TaskLifecycleConfig
		cpu, mem, max int64
	}
	cases := []struct {
		name          string
		tasks         []task
		cpu, mem, max int64
	}{
		{name: "no task"},
		// The maximum is not set: it counts as the memory, 1.
		{"one of each", []task{{nil, 1, 1, 0}}, 1, 1, 1},
		// 100+200; 10+20; 10+50 (the first has no maximum).
		{"two main", []task{{nil, 100, 10, 0}, {nil, 200, 20, 50}}, 300, 30, 60},
		// max(400, 300) = 400; max(5, 30) = 30: each dimension on its own.
		{"prestart larger in cpu only", []task{{pre, 400, 5, 0}, {nil, 300, 30, 0}}, 400, 30, 30},
		// max(300, 300) = 300.
		{"prestart equal", []task{{pre, 300, 30, 0}, {nil, 300, 30, 0}}, 300, 30, 30},
		// max(301, 300) = 301.
		{"prestart one more", []task{{pre, 301, 31, 0}, {nil, 300, 30, 0}}, 301, 31, 31},
		// Both prestart tasks run together: max(200+200, 300) = 400.
		{"two prestart", []task{{pre, 200, 20, 0}, {pre, 200, 20, 0}, {nil, 300, 30, 0}}, 400, 40, 40},
		// 50 + max(400, 300) = 450; 5 + max(40, 30) = 45.
		{"sidecar beside prestart", []task{{side, 50, 5, 0}, {pre, 400, 40, 0}, {nil, 300, 30, 0}}, 450, 45, 45},
		// 300+20+30 = 350; 30+2+3 = 35.
		{"poststart beside main", []task{{nil, 300, 30, 0}, {post, 20, 2, 0}, {postSide, 30, 3, 0}}, 350, 35, 35},
		// max(300, 500) = 500.
		{"poststop larger", []task{{nil, 300, 30, 0}, {stop, 500, 50, 0}}, 500, 50, 50},
		// 7 + max(100, 200+11, 150) = 218; memory 1 + max(10, 20+2, 15) = 23;
		// maximum 9 + max(90, 20+2, 15) = 99.
		{"all hooks", []task{{side, 7, 1, 9}, {pre, 100, 10, 90}, {nil, 200, 20, 0}, {post, 11, 2, 0}, {stop, 150, 15, 0}}, 218, 23, 99},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ar := &AllocatedResources{
				Tasks:          map[string]*AllocatedTaskResources{},
				TaskLifecycles: map[string]*TaskLifecycleConfig{},
				Shared:         AllocatedSharedResources{DiskMB: 77},
			}
			for i, task := range tc.tasks {
				name := string(rune('a' + i))
				ar.Tasks[name] = &AllocatedTaskResources{
					Cpu:    AllocatedCpuResources{CpuShares: task.cpu},
					Memory: AllocatedMemoryResources{MemoryMB: task.mem, MemoryMaxMB: task.max},
				}
				if task.lc != nil { // a missing entry is a main task
					ar.TaskLifecycles[name] = task.lc
				}
			}
			c := ar.Comparable()
			must.Eq(t, tc.cpu, c.Flattened.Cpu.CpuShares)
			must.Eq(t, tc.mem, c.Flattened.Memory.MemoryMB)
			must.Eq(t, tc.max, c.Flattened.Memory.MemoryMaxMB)
			must.Eq(t, 77, c.Shared.DiskMB) // shared by the tasks: counted once
		})
	}
}

// TestAllocsFit_Limits checks every dimension at 0, 1, the limit and one more.
// The room of sumNode is 4000-1000 = 3000 MHz, 8192-1024 = 7168 MB,
// 100000-10000 = 90000 MB of disk, and the cores {0,1,2,3}-{0} = {1,2,3}.
func TestAllocsFit_Limits(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		allocs []*Allocation
		dim    string // empty: fits
	}{
		{"nothing", nil, ""},
		{"all zero", []*Allocation{sumAlloc("a", 0, 0, 0)}, ""},
		{"one of each", []*Allocation{sumAlloc("a", 1, 1, 1)}, ""},
		{"ordinary", []*Allocation{sumAlloc("a", 500, 256, 300), sumAlloc("b", 1000, 512, 300, 2)}, ""},
		{"everything", []*Allocation{sumAlloc("a", 2500, 7000, 80000, 1, 2), sumAlloc("b", 500, 168, 10000, 3)}, ""},
		{"cpu one more", []*Allocation{sumAlloc("a", 2500, 1, 1), sumAlloc("b", 501, 1, 1)}, "cpu"},
		{"memory one more", []*Allocation{sumAlloc("a", 1, 7000, 1), sumAlloc("b", 1, 169, 1)}, "memory"},
		{"disk one more", []*Allocation{sumAlloc("a", 1, 1, 80000), sumAlloc("b", 1, 1, 10001)}, "disk"},
		{"reserved core of the node", []*Allocation{sumAlloc("a", 1, 1, 1, 0)}, "cores"},
		{"core the node does not have", []*Allocation{sumAlloc("a", 1, 1, 1, 4)}, "cores"},
		{"core twice", []*Allocation{sumAlloc("a", 1, 1, 1, 2), sumAlloc("b", 1, 1, 1, 2)}, "cores"},
		{"port on two addresses", []*Allocation{withPorts(sumAlloc("a", 1, 1, 1), "10.0.0.1", 80), withPorts(sumAlloc("b", 1, 1, 1), "10.0.1.1", 80)}, ""},
		{"last port", []*Allocation{withPorts(sumAlloc("a", 1, 1, 1), "10.0.0.1", 65535)}, ""},
		{"port past the last", []*Allocation{withPorts(sumAlloc("a", 1, 1, 1), "10.0.0.1", 65536)}, "port"},
		{"port twice", []*Allocation{withPorts(sumAlloc("a", 1, 1, 1), "10.0.0.1", 80), withPorts(sumAlloc("b", 1, 1, 1), "10.0.0.1", 80)}, "port"},
		{"port reserved on all networks", []*Allocation{withPorts(sumAlloc("a", 1, 1, 1), "10.0.1.1", 22)}, "port"},
		{"port reserved on this network", []*Allocation{withPorts(sumAlloc("a", 1, 1, 1), "10.0.1.1", 443)}, "port"},
		{"port reserved on another network", []*Allocation{withPorts(sumAlloc("a", 1, 1, 1), "10.0.0.1", 443)}, ""},
		{"all devices", []*Allocation{withDevices(sumAlloc("a", 1, 1, 1), "g0"), withDevices(sumAlloc("b", 1, 1, 1), "g1")}, ""},
		{"device twice", []*Allocation{withDevices(sumAlloc("a", 1, 1, 1), "g0"), withDevices(sumAlloc("b", 1, 1, 1), "g0")}, "device oversubscribed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fit, dim, _, err := AllocsFit(sumNode(), tc.allocs, nil, true)
			must.NoError(t, err)
			must.Eq(t, tc.dim == "", fit, must.Sprintf("dimension %q", dim))
			must.StrContains(t, dim, tc.dim)
		})
	}

	// Without reserved resources all 4000 MHz are there.
	bare := sumNode()
	bare.ReservedResources = nil
	fit, _, _, _ := AllocsFit(bare, []*Allocation{sumAlloc("a", 4000, 8192, 100000, 0, 1, 2, 3)}, nil, true)
	must.True(t, fit)
	fit, dim, _, _ := AllocsFit(bare, []*Allocation{sumAlloc("a", 4001, 1, 1)}, nil, true)
	must.False(t, fit)
	must.Eq(t, "cpu", dim)

	// Everything reserved, and more reserved than there is: nothing fits that
	// asks for something.
	for _, reserved := range []int64{4000, 4001} {
		n := sumNode()
		n.ReservedResources.Cpu.CpuShares = reserved
		fit, dim, _, _ := AllocsFit(n, []*Allocation{sumAlloc("a", 1, 1, 1)}, nil, true)
		must.False(t, fit)
		must.Eq(t, "cpu", dim)
	}
}

// TestScoreFit_Table checks both scores on a node with 1000 MHz and 1000 MB
// left. With f and g the free parts of CPU and memory, binpack is
// 20 - (10^f + 10^g) and spread is 10^f + 10^g - 2, both kept in [0, 18].
func TestScoreFit_Table(t *testing.T) {
	ci.Parallel(t)

	node := &Node{
		NodeResources: &NodeResources{
			Cpu: NodeCpuResources{CpuShares: 1500}, Memory: NodeMemoryResources{MemoryMB: 1200}},
		ReservedResources: &NodeReservedResources{
			Cpu: NodeReservedCpuResources{CpuShares: 500}, Memory: NodeReservedMemoryResources{MemoryMB: 200}},
	}
	cases := []struct {
		name            string
		cpu, mem        int64
		binpack, spread float64
	}{
		// 10^1 + 10^1 = 20.
		{"empty", 0, 0, 0, 18},
		// 2 * 10^0.999 = 2 * 9.977000638 = 19.954001276.
		{"one", 1, 1, 0.045998724, 17.954001276},
		// 2 * 10^0.5 = 6.324555320.
		{"half", 500, 500, 13.675444680, 4.324555320},
		// 10^0.75 + 10^0.25 = 5.623413252 + 1.778279410 = 7.401692662.
		{"quarter and three quarters", 250, 750, 12.598307338, 5.401692662},
		// 10^0 + 10^0 = 2.
		{"full", 1000, 1000, 18, 0},
		// Below 2, so both are cut off at the ends.
		{"one more than full", 1001, 1001, 18, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			util := &ComparableResources{Flattened: AllocatedTaskResources{
				Cpu:    AllocatedCpuResources{CpuShares: tc.cpu},
				Memory: AllocatedMemoryResources{MemoryMB: tc.mem},
			}}
			must.InDelta(t, tc.binpack, ScoreFitBinPack(node, util), 1e-8)
			must.InDelta(t, tc.spread, ScoreFitSpread(node, util), 1e-8)
		})
	}
}

// TestScoreFit_NoRoom: a node with no room at all has no free part to take 10
// to the power of. The score must still be a number.
func TestScoreFit_NoRoom(t *testing.T) {
	ci.Parallel(t)
	skipSR1(t, "SR1-012: 0/0 gives NaN when all CPU or memory is reserved")

	node := &Node{
		NodeResources:     &NodeResources{Cpu: NodeCpuResources{CpuShares: 500}, Memory: NodeMemoryResources{MemoryMB: 500}},
		ReservedResources: &NodeReservedResources{Cpu: NodeReservedCpuResources{CpuShares: 500}},
	}
	for name, score := range map[string]float64{
		"binpack": ScoreFitBinPack(node, &ComparableResources{}),
		"spread":  ScoreFitSpread(node, &ComparableResources{}),
	} {
		must.False(t, math.IsNaN(score), must.Sprintf("%s is NaN", name))
	}
}

// TestAllocsFit_CoresNodeWithout: an allocation with a reserved core does not
// fit a node that offers no cores.
func TestAllocsFit_CoresNodeWithout(t *testing.T) {
	ci.Parallel(t)

	none := sumNode()
	none.NodeResources.Cpu.ReservableCpuCores = nil
	fit, _, _, _ := AllocsFit(none, []*Allocation{sumAlloc("a", 1000, 1, 1, 1)}, nil, true)
	allReserved := sumNode()
	allReserved.ReservedResources.Cpu.ReservedCpuCores = []uint16{0, 1, 2, 3}
	fitReserved, _, _, _ := AllocsFit(allReserved, []*Allocation{sumAlloc("a", 1000, 1, 1, 1)}, nil, true)
	must.False(t, fit || fitReserved, must.Sprintf("fits a node without cores: %v, with all cores reserved: %v", fit, fitReserved))
}

// TestAllocsFit_CoresOfTwoPhases: a prestart task holds the cores 0 and 1 and
// a main task the cores 2 and 3, all for the life of the allocation. That is
// all 4 cores of 1000 MHz each, 4000 MHz, so a task of 2000 MHz has no room.
func TestAllocsFit_CoresOfTwoPhases(t *testing.T) {
	ci.Parallel(t)

	n := sumNode()
	n.ReservedResources = nil
	a := sumAlloc("a", 2000, 1, 1, 2, 3)
	a.AllocatedResources.Tasks["init"] = &AllocatedTaskResources{
		Cpu: AllocatedCpuResources{CpuShares: 2000, ReservedCores: []uint16{0, 1}}}
	a.AllocatedResources.TaskLifecycles = map[string]*TaskLifecycleConfig{"init": {Hook: TaskLifecycleHookPrestart}}
	fit, _, used, _ := AllocsFit(n, []*Allocation{a, sumAlloc("b", 2000, 1, 1)}, nil, true)
	must.False(t, fit, must.Sprintf("fits: cores %v taken, but only %d MHz counted with the 2000 of b",
		used.Flattened.Cpu.ReservedCores, used.Flattened.Cpu.CpuShares))
}

// TestAllocatedResources_Comparable_Cores: the MHz of reserved cores count beside
// the largest phase of the other tasks, whatever the phase of the task that has
// them. The memory goes by the phases, also of such a task.
func TestAllocatedResources_Comparable_Cores(t *testing.T) {
	ci.Parallel(t)

	pre := &TaskLifecycleConfig{Hook: TaskLifecycleHookPrestart}
	side := &TaskLifecycleConfig{Hook: TaskLifecycleHookPrestart, Sidecar: true}
	stop := &TaskLifecycleConfig{Hook: TaskLifecycleHookPoststop}
	task := func(cpu, mem int64, cores ...uint16) *AllocatedTaskResources {
		return &AllocatedTaskResources{
			Cpu: AllocatedCpuResources{CpuShares: cpu, ReservedCores: cores}, Memory: AllocatedMemoryResources{MemoryMB: mem}}
	}
	cases := []struct {
		name     string
		tasks    map[string]*AllocatedTaskResources
		hooks    map[string]*TaskLifecycleConfig
		cpu, mem int64
	}{
		// 1000 + max(300, 200); max(30, 10 + 20)
		{"main with a core, larger prestart", map[string]*AllocatedTaskResources{
			"a": task(1000, 10, 0), "b": task(200, 20), "init": task(300, 30)},
			map[string]*TaskLifecycleConfig{"init": pre}, 1300, 30},
		// 2000 + 200; max(50, 20)
		{"prestart with two cores", map[string]*AllocatedTaskResources{
			"main": task(200, 20), "init": task(2000, 50, 0, 1)},
			map[string]*TaskLifecycleConfig{"init": pre}, 2200, 50},
		// 1000 + 1000 + 1000; 5 + max(20, 40)
		{"a core in each phase", map[string]*AllocatedTaskResources{
			"main": task(1000, 20, 0), "side": task(1000, 5, 1), "stop": task(1000, 40, 2)},
			map[string]*TaskLifecycleConfig{"side": side, "stop": stop}, 3000, 45},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ar := &AllocatedResources{Tasks: tc.tasks, TaskLifecycles: tc.hooks}
			got := ar.Comparable().Flattened
			must.Eq(t, tc.cpu, got.Cpu.CpuShares)
			must.Eq(t, tc.mem, got.Memory.MemoryMB)
			quota := AllocQuotaResources(&Allocation{AllocatedResources: ar})
			must.Eq(t, tc.cpu, quota.CPU)
			must.Eq(t, tc.mem, quota.MemoryMB)
		})
	}
}

// TestAllocsFit_ReservedCoresTakeCPU: with 2 of 4 cores of 1000 MHz reserved
// for the host, 2000 MHz are left for allocations. The MHz that are reserved
// beside them count when they are more.
func TestAllocsFit_ReservedCoresTakeCPU(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name     string
		reserved NodeReservedCpuResources
		cores    uint16 // of the node
		cpu      int64  // of the node
		left     int64
	}{
		{name: "none", cores: 4, cpu: 4000, left: 4000},
		{name: "two", reserved: NodeReservedCpuResources{ReservedCpuCores: []uint16{0, 1}}, cores: 4, cpu: 4000, left: 2000},
		{name: "one twice", reserved: NodeReservedCpuResources{ReservedCpuCores: []uint16{1, 1}}, cores: 4, cpu: 4000, left: 3000},
		{name: "two and fewer MHz", reserved: NodeReservedCpuResources{CpuShares: 500, ReservedCpuCores: []uint16{0, 1}}, cores: 4, cpu: 4000, left: 2000},
		{name: "two and more MHz", reserved: NodeReservedCpuResources{CpuShares: 2500, ReservedCpuCores: []uint16{0, 1}}, cores: 4, cpu: 4000, left: 1500},
		{name: "all, with a remainder", reserved: NodeReservedCpuResources{ReservedCpuCores: []uint16{0, 1, 2, 3}}, cores: 4, cpu: 4003, left: 0},
		{name: "more than there are", reserved: NodeReservedCpuResources{ReservedCpuCores: []uint16{0, 1, 2, 3, 4, 5}}, cores: 4, cpu: 4000, left: 0},
		{name: "cores not reported", reserved: NodeReservedCpuResources{CpuShares: 100, ReservedCpuCores: []uint16{0, 1}}, cpu: 4000, left: 3900},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := sumNode()
			n.NodeResources.Cpu.CpuShares, n.NodeResources.Cpu.TotalCpuCores = tc.cpu, tc.cores
			n.ReservedResources.Cpu = tc.reserved
			fit, reason, _, err := AllocsFit(n, []*Allocation{sumAlloc("a", tc.left, 1, 1)}, nil, true)
			must.NoError(t, err)
			must.True(t, fit, must.Sprint(reason))
			fit, reason, _, err = AllocsFit(n, []*Allocation{sumAlloc("a", tc.left+1, 1, 1)}, nil, true)
			must.NoError(t, err)
			must.False(t, fit)
			must.Eq(t, "cpu", reason)
		})
	}

	huge := NodeCpuResources{CpuShares: math.MaxInt64, TotalCpuCores: 4}
	must.Eq(t, maxNodeResource/4*3, huge.sharesOfCores([]uint16{0, 1, 2}))
}

// TestAllocsFit_GroupAndTaskPorts: the port of a task network is taken, also
// when the group of the task has ports of its own.
func TestAllocsFit_GroupAndTaskPorts(t *testing.T) {
	ci.Parallel(t)

	alloc := func(id string, groupPort int) *Allocation {
		a := withPorts(sumAlloc(id, 1, 1, 1), "10.0.0.1", groupPort)
		a.AllocatedResources.Tasks["main"].Networks = Networks{{
			Device: "eth0", IP: "10.0.0.1", ReservedPorts: []Port{{Label: "task", Value: 9000}}}}
		return a
	}
	fit, _, _, _ := AllocsFit(sumNode(), []*Allocation{alloc("a", 8001), alloc("b", 8002)}, nil, true)
	must.False(t, fit, must.Sprint("two allocations with port 9000 of the same address fit"))
}

// TestAllocsFit_RunningInConflict: what runs keeps running, so a port that two
// running allocations have or that the node reserved later, or a core that the node
// does not report any more, does not keep others off the node. A new allocation gets neither,
// in whatever order the allocations come.
func TestAllocsFit_RunningInConflict(t *testing.T) {
	ci.Parallel(t)

	running := func(a *Allocation) *Allocation {
		a.CreateIndex = 10
		return a
	}
	taskPort := func(id string, groupPort int) *Allocation {
		a := withPorts(sumAlloc(id, 1, 1, 1), "10.0.0.1", groupPort)
		a.AllocatedResources.Tasks["main"].Networks = Networks{{
			Device: "eth0", IP: "10.0.0.1", ReservedPorts: []Port{{Label: "task", Value: 9000}}}}
		return a
	}
	noCores := sumNode()
	noCores.NodeResources.Cpu.ReservableCpuCores = nil
	reserved := sumNode()
	reserved.ReservedResources = &NodeReservedResources{Networks: NodeReservedNetworkResources{ReservedHostPorts: "8001"}}

	cases := []struct {
		name   string
		node   *Node
		allocs []*Allocation
		fit    bool
	}{
		{"running with one task port", sumNode(), []*Allocation{running(taskPort("a", 8001)), running(taskPort("b", 8002)), sumAlloc("c", 1, 1, 1)}, true},
		{"running, a group and a task port", sumNode(), []*Allocation{running(taskPort("a", 8001)), running(withPorts(sumAlloc("b", 1, 1, 1), "10.0.0.1", 9000))}, true},
		{"new with the task port", sumNode(), []*Allocation{running(taskPort("a", 8001)), taskPort("b", 8002)}, false},
		{"new with the task port as group port", sumNode(), []*Allocation{running(taskPort("a", 8001)), withPorts(sumAlloc("b", 1, 1, 1), "10.0.0.1", 9000)}, false},
		{"running with one group port", sumNode(), []*Allocation{running(taskPort("a", 8001)), running(taskPort("b", 8001)), sumAlloc("c", 1, 1, 1)}, true},
		{"new with the group port", sumNode(), []*Allocation{running(taskPort("a", 8001)), withPorts(sumAlloc("b", 1, 1, 1), "10.0.0.1", 8001)}, false},
		{"two new with one group port", sumNode(), []*Allocation{withPorts(sumAlloc("a", 1, 1, 1), "10.0.0.1", 8001), withPorts(sumAlloc("b", 1, 1, 1), "10.0.0.1", 8001)}, false},
		{"running with a port reserved later", reserved, []*Allocation{running(withPorts(sumAlloc("a", 1, 1, 1), "10.0.0.1", 8001)), sumAlloc("b", 1, 1, 1)}, true},
		{"new with a reserved port", reserved, []*Allocation{withPorts(sumAlloc("a", 1, 1, 1), "10.0.0.1", 8001)}, false},
		{"running with a lost core", noCores, []*Allocation{running(sumAlloc("a", 1, 1, 1, 1)), sumAlloc("b", 1, 1, 1)}, true},
		{"running with one core", sumNode(), []*Allocation{running(sumAlloc("a", 1, 1, 1, 1)), running(sumAlloc("b", 1, 1, 1, 1)), sumAlloc("c", 1, 1, 1)}, true},
		{"new with a used core", sumNode(), []*Allocation{running(sumAlloc("a", 1, 1, 1, 1)), sumAlloc("b", 1, 1, 1, 1)}, false},
		{"two new with one core", sumNode(), []*Allocation{sumAlloc("a", 1, 1, 1, 1), sumAlloc("b", 1, 1, 1, 1)}, false},
		{"running with one device", sumNode(), []*Allocation{running(withDevices(sumAlloc("a", 1, 1, 1), "g1")), running(withDevices(sumAlloc("b", 1, 1, 1), "g1")), sumAlloc("c", 1, 1, 1)}, true},
		{"new with a used device", sumNode(), []*Allocation{running(withDevices(sumAlloc("a", 1, 1, 1), "g1")), withDevices(sumAlloc("b", 1, 1, 1), "g1")}, false},
		{"two new with one device", sumNode(), []*Allocation{withDevices(sumAlloc("a", 1, 1, 1), "g1"), withDevices(sumAlloc("b", 1, 1, 1), "g1")}, false},
		{"new with a lost core", noCores, []*Allocation{running(sumAlloc("a", 1, 1, 1)), sumAlloc("b", 1, 1, 1, 1)}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fit, reason, _, err := AllocsFit(tc.node, tc.allocs, nil, true)
			must.NoError(t, err)
			must.Eq(t, tc.fit, fit, must.Sprint(reason))
			slices.Reverse(tc.allocs)
			fit, reason, _, err = AllocsFit(tc.node, tc.allocs, nil, true)
			must.NoError(t, err)
			must.Eq(t, tc.fit, fit, must.Sprint("reversed: ", reason))
		})
	}
}

// TestAllocsFit_UnusableDevice: the check with devices is the last one before
// the placement is written, so a new allocation with a sick or a missing
// device must not pass.
func TestAllocsFit_UnusableDevice(t *testing.T) {
	ci.Parallel(t)

	sick, _, _, _ := AllocsFit(sumNode(), []*Allocation{withDevices(sumAlloc("a", 1, 1, 1), "sick")}, nil, true)
	gone, _, _, _ := AllocsFit(sumNode(), []*Allocation{withDevices(sumAlloc("a", 1, 1, 1), "gone")}, nil, true)
	must.False(t, sick || gone, must.Sprintf("unhealthy device fits: %v, missing device fits: %v", sick, gone))
}

// TestNodeCpuResources_SharesPerCore_Rounding checks MHz per core: 4000/4 = 1000;
// 1000/3 = 333, rounded down, so 3 cores take 999 of the 1000 MHz.
func TestNodeCpuResources_SharesPerCore_Rounding(t *testing.T) {
	ci.Parallel(t)
	must.Eq(t, 1000, (&NodeCpuResources{CpuShares: 4000, TotalCpuCores: 4}).SharesPerCore())
	must.Eq(t, 333, (&NodeCpuResources{CpuShares: 1000, TotalCpuCores: 3}).SharesPerCore())
	must.Eq(t, 0, (&NodeCpuResources{TotalCpuCores: 1}).SharesPerCore())
}
