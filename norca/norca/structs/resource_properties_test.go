// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math"
	"math/rand"
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// sumSeed is the first seed of the property tests. Each trial has a seed of
// its own, which a failure prints.
const sumSeed = 20261222

func forSeeds(t *testing.T, trials int, f func(t *testing.T, r *rand.Rand, seed int64)) {
	t.Helper()
	for i := range int64(trials) {
		seed := sumSeed + i
		f(t, rand.New(rand.NewSource(seed)), seed)
		if t.Failed() {
			t.Fatalf("failed with seed %d", seed)
		}
	}
}

// pick returns a value that is often at an edge.
func pick(r *rand.Rand, limit int64) int64 {
	switch r.Intn(5) {
	case 0:
		return 0
	case 1:
		return 1
	case 2:
		return limit
	default:
		return r.Int63n(limit + 1)
	}
}

func randomCores(r *rand.Rand, from []uint16) []uint16 {
	var out []uint16
	for _, c := range from {
		if r.Intn(3) == 0 {
			out = append(out, c)
		}
	}
	return out
}

func randomComparable(r *rand.Rand, cores []uint16) *ComparableResources {
	mem := pick(r, 1<<20)
	var memMax int64
	if r.Intn(2) == 0 {
		memMax = mem + pick(r, 1<<20)
	}
	return &ComparableResources{
		Flattened: AllocatedTaskResources{
			Cpu:    AllocatedCpuResources{CpuShares: pick(r, 1<<20), ReservedCores: randomCores(r, cores)},
			Memory: AllocatedMemoryResources{MemoryMB: mem, MemoryMaxMB: memMax},
		},
		Shared: AllocatedSharedResources{DiskMB: pick(r, 1<<30)},
	}
}

// numbers are the dimensions of a sum that Add and Subtract both handle.
func numbers(c *ComparableResources) string {
	cores := append([]uint16{}, c.Flattened.Cpu.ReservedCores...)
	slices.Sort(cores)
	return fmt.Sprint(c.Flattened.Cpu.CpuShares, c.Flattened.Memory.MemoryMB,
		c.Flattened.Memory.MemoryMaxMB, c.Shared.DiskMB, cores)
}

// TestComparableResources_AddSubtract: what is added and then subtracted
// leaves the start value. The cores of the two are different, as those of two
// allocations are. Networks and devices are not subtracted, by contract.
func TestComparableResources_AddSubtract(t *testing.T) {
	ci.Parallel(t)
	forSeeds(t, 2000, func(t *testing.T, r *rand.Rand, seed int64) {
		a := randomComparable(r, []uint16{0, 1, 2, 3})
		b := randomComparable(r, []uint16{4, 5, 6, 7})
		before, delta := numbers(a), numbers(b)
		a.Add(b)
		a.Subtract(b)
		must.Eq(t, before, numbers(a), must.Sprintf("seed %d", seed))
		must.Eq(t, delta, numbers(b), must.Sprintf("the argument changed, seed %d", seed))
	})
}

// TestComparableResources_SupersetBothWays: two sums that cover each other
// are equal in all compared dimensions. Both sides have a core here, because
// a side without cores is SR1-010.
func TestComparableResources_SupersetBothWays(t *testing.T) {
	ci.Parallel(t)
	both := 0
	forSeeds(t, 5000, func(t *testing.T, r *rand.Rand, seed int64) {
		small := func() *ComparableResources { // small ranges, so that equal ones occur
			return &ComparableResources{
				Flattened: AllocatedTaskResources{
					Cpu:    AllocatedCpuResources{CpuShares: r.Int63n(2), ReservedCores: append([]uint16{9}, randomCores(r, []uint16{0, 1})...)},
					Memory: AllocatedMemoryResources{MemoryMB: r.Int63n(2)},
				},
				Shared: AllocatedSharedResources{DiskMB: r.Int63n(2)},
			}
		}
		a, b := small(), small()
		ab, _ := a.Superset(b)
		ba, _ := b.Superset(a)
		must.Eq(t, numbers(a) == numbers(b), ab && ba, must.Sprintf("seed %d", seed))
		if ab && ba {
			both++
		}
	})
	must.Positive(t, both)
}

// TestAllocatedResources_Comparable_CoversTheClient compares the usage of an
// allocation with what the client runs in its three phases (see the states of
// client/allocrunner/tasklifecycle): prestart tasks and sidecars; sidecars,
// main and poststart tasks; poststop tasks, when all others are dead. The sum
// is never less than the largest phase. It is more only when the poststop
// tasks are the largest, as the sidecars are counted beside them.
func TestAllocatedResources_Comparable_CoversTheClient(t *testing.T) {
	ci.Parallel(t)
	exact := 0
	forSeeds(t, 3000, func(t *testing.T, r *rand.Rand, seed int64) {
		ar := &AllocatedResources{Tasks: map[string]*AllocatedTaskResources{}, TaskLifecycles: map[string]*TaskLifecycleConfig{}}
		var phase [3]int64 // MHz of the three phases
		var sidecars int64
		for i := range r.Intn(7) {
			name, cpu := fmt.Sprint(i), pick(r, 1000)
			ar.Tasks[name] = &AllocatedTaskResources{Cpu: AllocatedCpuResources{CpuShares: cpu}}
			switch r.Intn(5) {
			case 0:
				phase[1] += cpu
			case 1:
				ar.TaskLifecycles[name] = &TaskLifecycleConfig{Hook: "poststart", Sidecar: r.Intn(2) == 0}
				phase[1] += cpu
			case 2:
				ar.TaskLifecycles[name] = &TaskLifecycleConfig{Hook: "prestart"}
				phase[0] += cpu
			case 3:
				ar.TaskLifecycles[name] = &TaskLifecycleConfig{Hook: "prestart", Sidecar: true}
				phase[0] += cpu
				phase[1] += cpu
				sidecars += cpu
			case 4:
				ar.TaskLifecycles[name] = &TaskLifecycleConfig{Hook: "poststop"}
				phase[2] += cpu
			}
		}
		peak := max(phase[0], phase[1], phase[2])
		got := ar.Comparable().Flattened.Cpu.CpuShares
		must.GreaterEq(t, peak, got, must.Sprintf("seed %d", seed))
		if phase[2]+sidecars <= max(phase[0], phase[1]) {
			exact++
			must.Eq(t, peak, got, must.Sprintf("seed %d", seed))
		}
	})
	must.Positive(t, exact)
}

func randomAllocs(r *rand.Rand) []*Allocation {
	allocs := make([]*Allocation, r.Intn(6))
	for i := range allocs {
		a := sumAlloc(fmt.Sprint(i), pick(r, 900), pick(r, 1800), pick(r, 22000), randomCores(r, []uint16{1, 2, 3, 3})...)
		slices.Sort(a.AllocatedResources.Tasks["main"].Cpu.ReservedCores)
		a.AllocatedResources.Tasks["main"].Cpu.ReservedCores = slices.Compact(a.AllocatedResources.Tasks["main"].Cpu.ReservedCores)
		if r.Intn(2) == 0 {
			withPorts(a, []string{"10.0.0.1", "10.0.1.1"}[r.Intn(2)], []int{22, 80, 443, 8080, 65535, 9000 + r.Intn(100)}[r.Intn(6)])
		}
		if r.Intn(4) == 0 {
			withDevices(a, []string{"g0", "g1"}[r.Intn(2)])
		}
		if r.Intn(6) == 0 {
			a.ClientStatus = AllocClientStatusFailed
		}
		allocs[i] = a
	}
	return allocs
}

// TestAllocsFit_Properties: the answer does not depend on the order of the
// allocations; without one of them what fitted still fits; and what fits is
// within the room of the node, counted here without the code under test.
func TestAllocsFit_Properties(t *testing.T) {
	ci.Parallel(t)
	fits := 0
	forSeeds(t, 4000, func(t *testing.T, r *rand.Rand, seed int64) {
		node, allocs := sumNode(), randomAllocs(r)
		fit, dim, used, err := AllocsFit(node, allocs, nil, true)
		must.NoError(t, err)

		shuffled := slices.Clone(allocs)
		r.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		fit2, _, used2, _ := AllocsFit(node, shuffled, nil, true)
		must.Eq(t, fit, fit2, must.Sprintf("order changes the answer, seed %d, %q", seed, dim))
		must.Eq(t, numbers(used), numbers(used2), must.Sprintf("seed %d", seed))

		if want := roomy(allocs); want != fit {
			t.Errorf("seed %d: fit is %v (%q), counted by hand %v", seed, fit, dim, want)
		}
		if !fit {
			return
		}
		fits++
		for i := range allocs {
			less := slices.Delete(slices.Clone(allocs), i, i+1)
			ok, why, _, _ := AllocsFit(node, less, nil, true)
			must.True(t, ok, must.Sprintf("seed %d: does not fit (%s) without allocation %d", seed, why, i))
		}
	})
	must.Greater(t, 200, fits) // both answers must occur often
	must.Less(t, 3800, fits)
}

// roomy says whether the allocations fit the room of sumNode: 3500 MHz,
// 7168 MB, 90000 MB, and each core, port and device once.
func roomy(allocs []*Allocation) bool {
	var cpu, mem, disk int64
	seen := map[string]bool{"port 10.0.0.1:22": true, "port 10.0.1.1:22": true, "port 10.0.1.1:443": true}
	once := func(key string) bool {
		was := seen[key]
		seen[key] = true
		return !was
	}
	ok := true
	for _, a := range allocs {
		if a.ClientStatus == AllocClientStatusFailed {
			continue
		}
		task := a.AllocatedResources.Tasks["main"]
		cpu, mem, disk = cpu+task.Cpu.CpuShares, mem+task.Memory.MemoryMB, disk+a.AllocatedResources.Shared.DiskMB
		for _, c := range task.Cpu.ReservedCores {
			ok = once(fmt.Sprint("core ", c)) && ok
		}
		for _, p := range a.AllocatedResources.Shared.Ports {
			ok = once(fmt.Sprintf("port %s:%d", p.HostIP, p.Value)) && ok
		}
		for _, d := range task.Devices {
			ok = once("device "+d.DeviceIDs[0]) && ok
		}
	}
	return ok && cpu <= 3500 && mem <= 7168 && disk <= 90000
}

// TestScoreFit_Properties: scores are finite and in [0, 18], and with more
// usage binpack never falls and spread never rises. The node has room, a node
// without is SR1-012.
func TestScoreFit_Properties(t *testing.T) {
	ci.Parallel(t)
	forSeeds(t, 5000, func(t *testing.T, r *rand.Rand, seed int64) {
		cpu, mem := 1+pick(r, 1<<20), 1+pick(r, 1<<22)
		resCPU, resMem := pick(r, 1<<12), pick(r, 1<<14)
		checkScores(t, cpu, mem, resCPU, resMem, pick(r, cpu), pick(r, mem), pick(r, cpu), pick(r, mem))
		if t.Failed() {
			t.Fatalf("seed %d", seed)
		}
	})
}

// checkScores checks a node with cpu and mem left beside its reserve.
func checkScores(t *testing.T, cpu, mem, resCPU, resMem, useCPU, useMem, moreCPU, moreMem int64) {
	t.Helper()
	node := &Node{
		NodeResources: &NodeResources{
			Cpu: NodeCpuResources{CpuShares: cpu + resCPU}, Memory: NodeMemoryResources{MemoryMB: mem + resMem}},
		ReservedResources: &NodeReservedResources{
			Cpu: NodeReservedCpuResources{CpuShares: resCPU}, Memory: NodeReservedMemoryResources{MemoryMB: resMem}},
	}
	use := func(c, m int64) *ComparableResources {
		return &ComparableResources{Flattened: AllocatedTaskResources{
			Cpu: AllocatedCpuResources{CpuShares: c}, Memory: AllocatedMemoryResources{MemoryMB: m}}}
	}
	pack, spread := ScoreFitBinPack(node, use(useCPU, useMem)), ScoreFitSpread(node, use(useCPU, useMem))
	for _, s := range []float64{pack, spread} {
		if math.IsNaN(s) || s < 0 || s > 18 {
			t.Errorf("score %v out of [0, 18]", s)
		}
	}
	const rounding = 1e-9
	if p := ScoreFitBinPack(node, use(useCPU+moreCPU, useMem+moreMem)); p < pack-rounding {
		t.Errorf("binpack falls from %v to %v with more usage", pack, p)
	}
	if s := ScoreFitSpread(node, use(useCPU+moreCPU, useMem+moreMem)); s > spread+rounding {
		t.Errorf("spread rises from %v to %v with more usage", spread, s)
	}
}

func FuzzScoreFit(f *testing.F) {
	f.Add(uint32(1000), uint32(1000), uint32(0), uint32(0), uint32(500), uint32(500), uint32(1), uint32(1))
	f.Fuzz(func(t *testing.T, cpu, mem, resCPU, resMem, useCPU, useMem, moreCPU, moreMem uint32) {
		if cpu == 0 || mem == 0 {
			t.Skip("no room: SR1-012")
		}
		checkScores(t, int64(cpu), int64(mem), int64(resCPU), int64(resMem),
			int64(useCPU), int64(useMem), int64(moreCPU), int64(moreMem))
	})
}

// FuzzAllocsFit reads allocations from the input, 6 bytes each, and compares
// the answer with the sum counted by hand, in both orders.
func FuzzAllocsFit(f *testing.F) {
	f.Add([]byte{35, 71, 90, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		var allocs []*Allocation
		for ; len(data) >= 6 && len(allocs) < 40; data = data[6:] {
			a := sumAlloc(fmt.Sprint(len(allocs)), int64(data[0])*100, int64(data[1])*100, int64(data[2])*1000)
			for c := uint16(1); c <= 3; c++ {
				if data[3]&(1<<c) != 0 {
					task := a.AllocatedResources.Tasks["main"]
					task.Cpu.ReservedCores = append(task.Cpu.ReservedCores, c)
				}
			}
			if data[4] != 0 {
				withPorts(a, []string{"10.0.0.1", "10.0.1.1"}[data[4]&1], int(data[4])*257) // up to 65535
			}
			if data[5]&3 != 0 {
				withDevices(a, []string{"g0", "g1"}[data[5]&1])
			}
			if data[5]&128 != 0 {
				a.ClientStatus = AllocClientStatusFailed
			}
			allocs = append(allocs, a)
		}
		want := roomy(allocs)
		for range 2 {
			fit, dim, _, err := AllocsFit(sumNode(), allocs, nil, true)
			if err != nil || fit != want {
				t.Fatalf("fit is %v (%q, %v), counted by hand %v", fit, dim, err, want)
			}
			slices.Reverse(allocs)
		}
	})
}
