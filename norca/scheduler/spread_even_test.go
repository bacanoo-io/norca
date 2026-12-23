// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strconv"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// loadNodes fills each node to about a part of its CPU and memory with allocations of
// another job.
func (c *scoreCluster) loadNodes(random *rand.Rand, part func(*structs.Node) float64) {
	c.t.Helper()
	other := scoreJob("load", 1, 100, 200)
	c.upsertJob(other)
	var allocs []*structs.Allocation
	for _, n := range c.nodes {
		free := n.ComparableResources()
		free.Subtract(n.ComparableReservedResources())
		cpu, memory := free.Flattened.Cpu.CpuShares, free.Flattened.Memory.MemoryMB
		for used := int64(0); float64(used) < part(n)*float64(cpu); {
			size := min(int64(100+100*random.Intn(4)), cpu-used)
			a := affinityAlloc(other, n, len(allocs), int(size))
			a.ID = c.id()
			a.AllocatedResources.Tasks["web"].Memory.MemoryMB = size * memory / cpu
			used += size
			allocs = append(allocs, a)
		}
	}
	c.store(allocs...)
}

// evenSpreadCase is a job with an even spread over the datacenters dc0, dc1, ...
type evenSpreadCase struct {
	load []float64 // the part of the nodes of each datacenter that others use
	had  []int     // the instances that run in each before
	more int       // the instances to place

	down     string // a datacenter whose nodes go down
	affinity string // a datacenter that the job prefers
}

// result returns the instances that run in each datacenter after the evaluation.
func (tc evenSpreadCase) result(t *testing.T, seed int) []int {
	t.Helper()
	const nodes = 40 // of each datacenter
	dcs := len(tc.load)
	c := newScoreCluster(t, seed, nodes*dcs, datacenters(dcs))
	c.loadNodes(rand.New(rand.NewSource(int64(seed))), func(n *structs.Node) float64 {
		return tc.load[n.Datacenter[2]-'0']
	})
	var on []*structs.Node
	out := make([]int, dcs)
	for dc, had := range tc.had {
		for i := range had {
			on = append(on, c.nodes[i%nodes*dcs+dc])
		}
		if "dc"+strconv.Itoa(dc) != tc.down {
			out[dc] = had
		}
	}
	job := scoreJob("web", len(on)+tc.more, 50, 50)
	job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 50)}
	if tc.affinity != "" {
		job.Affinities = []*structs.Affinity{{LTarget: "${node.datacenter}", RTarget: tc.affinity, Operand: "=", Weight: 50}}
	}
	c.running(job, on...)
	for _, n := range c.nodes {
		if n.Datacenter == tc.down {
			must.NoError(t, c.h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, c.h.NextIndex(), n.ID, structs.NodeStatusDown, 1, nil))
		}
	}
	placed := c.count(c.place(job), nodeDatacenter)
	for dc := range out {
		out[dc] += placed["dc"+strconv.Itoa(dc)]
	}
	return out
}

// TestEvenSpread_NewDatacenter: 20 instances run in dc0, few in dc1, and dc2 is new. The new ones
// go to dc2 first and then to both, also when the empty nodes of dc2 have the lowest score
// of bin packing.
func TestEvenSpread_NewDatacenter(t *testing.T) {
	ci.Parallel(t)

	for _, load := range []float64{0, 0.5, 0.7} {
		for _, tc := range []struct {
			had, more int
			low, high int // in dc2 afterwards
		}{
			{had: 1, more: 1, low: 1, high: 1},
			{had: 1, more: 9, low: 4, high: 6},   // 5 is even
			{had: 5, more: 5, low: 4, high: 5},   // 5 is even
			{had: 5, more: 15, low: 8, high: 13}, // 12.5 is even
		} {
			got := evenSpreadCase{load: []float64{load, load, 0}, had: []int{20, tc.had, 0}, more: tc.more}.result(t, 1)
			must.Between(t, tc.low, got[2], tc.high, must.Sprintf("load %v, %+v: %v", load, tc, got))
			must.Eq(t, 20, got[0], must.Sprintf("load %v, %+v: %v", load, tc, got))
		}
	}
}

// TestEvenSpread_UselessDatacenter: other datacenters that take nothing do not change how the
// instances are placed in the first two, of which dc1 is fuller. It makes no difference why
// they take nothing, nor how many they have.
func TestEvenSpread_UselessDatacenter(t *testing.T) {
	ci.Parallel(t)

	for _, load := range [][]float64{{0.3, 0.6}, {0.5, 0.7}} {
		want := evenSpreadCase{load: load, had: []int{20, 20}, more: 20}.result(t, 1)
		must.Between(t, 26, want[0], 34, must.Sprintf("%v", want))
		for _, tc := range []struct {
			name string
			evenSpreadCase
		}{
			{"down with 20", evenSpreadCase{load: []float64{load[0], load[1], 0}, had: []int{20, 20, 20}, down: "dc2"}},
			{"full without any", evenSpreadCase{load: []float64{load[0], load[1], 1}, had: []int{20, 20, 0}, more: 20}},
			{"full with a few", evenSpreadCase{load: []float64{load[0], load[1], 1}, had: []int{20, 20, 3}, more: 20}},
			{"full with many", evenSpreadCase{load: []float64{load[0], load[1], 1}, had: []int{20, 20, 60}, more: 20}},
			{"three full ones", evenSpreadCase{load: []float64{load[0], load[1], 1, 1, 1}, had: []int{20, 20, 1, 3, 5}, more: 20}},
			{"six full ones", evenSpreadCase{load: []float64{load[0], load[1], 1, 1, 1, 1, 1, 1}, had: []int{20, 20, 1, 2, 3, 4, 5, 6}, more: 20}},
		} {
			got := tc.result(t, 1)
			must.Between(t, want[0]-1, got[0], want[0]+1, must.Sprintf("%s: %v, and %v without it", tc.name, got, want))
		}
	}
}

// randomSpread is a cluster with datacenters that can take instances of a job, and with others
// that cannot.
type randomSpread struct {
	seed int
	kind []string  // of each datacenter: usable, full, down, ineligible or filtered
	load []float64 // the part of its nodes that others use
	had  []int     // the instances of the job that run there before
	more int       // the instances to place
	size int       // the CPU and the memory of one
}

func newRandomSpread(seed int) *randomSpread {
	random := rand.New(rand.NewSource(int64(seed)))
	datacenters := 3 + random.Intn(4)
	usable := 2 + random.Intn(datacenters-2)
	s := &randomSpread{seed: seed, more: 1 + random.Intn(40), size: 50 * (1 + random.Intn(4))}
	all, base, near := s.more, 1+random.Intn(50), random.Intn(10) < 6
	for i := range datacenters {
		kind, load, had := "usable", float64(random.Intn(9))/10, random.Intn(61)
		switch {
		case i >= usable:
			kind = []string{"full", "full", "down", "ineligible", "filtered"}[random.Intn(5)]
			if random.Intn(2) == 0 {
				had = random.Intn(9)
			}
		case random.Intn(8) == 0:
			load, had = 0, 0 // new
		case near:
			had = base + random.Intn(2+base/10)
		}
		if kind == "full" {
			load = 1
		}
		s.kind, s.load, s.had = append(s.kind, kind), append(s.load, load), append(s.had, had)
		all += had
	}

	// A usable one has room for all instances of the job.
	const capacity = 12 * 3900 // MHz of its nodes
	if all*s.size > capacity/2 {
		s.size = 50
	}
	for i := range usable {
		s.load[i] = max(0, min(s.load[i], 0.85-float64(all*s.size)/capacity))
	}
	return s
}

// place evaluates the job, and returns how many instances were placed in all, and how many of
// them would have to be in another usable datacenter for the most even result. With
// usableOnly the cluster has no others.
func (s *randomSpread) place(t *testing.T, usableOnly bool) (placed, misplaced int) {
	t.Helper()
	const nodes = 12 // of each datacenter
	more := s.more
	var used []int
	for i, kind := range s.kind {
		if kind == "usable" || !usableOnly {
			used = append(used, i)
		} else if kind == "down" {
			more += s.had[i] // they are placed again
		}
	}
	name := func(i int) string { return fmt.Sprintf("dc%d", i) }
	c := newScoreCluster(t, s.seed+1, nodes*len(used), func(i int, n *structs.Node) {
		dc := used[i%len(used)]
		n.Datacenter = name(dc)
		n.Meta["filtered"] = strconv.FormatBool(s.kind[dc] == "filtered")
	})
	var on []*structs.Node
	for k, dc := range used {
		c.loadNodes(rand.New(rand.NewSource(int64(100*s.seed+dc))), func(n *structs.Node) float64 {
			if n.Datacenter == name(dc) {
				return s.load[dc]
			}
			return 0
		})
		for i := range s.had[dc] {
			on = append(on, c.nodes[i%nodes*len(used)+k])
		}
	}
	job := scoreJob("web", len(on)+more, s.size, s.size)
	job.Constraints = []*structs.Constraint{{LTarget: "${meta.filtered}", RTarget: "false", Operand: "="}}
	job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 50)}
	c.running(job, on...)
	for i, n := range c.nodes {
		switch s.kind[used[i%len(used)]] {
		case "down":
			must.NoError(t, c.h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, c.h.NextIndex(), n.ID, structs.NodeStatusDown, 1, nil))
		case "ineligible":
			must.NoError(t, c.h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, c.h.NextIndex(), n.ID, structs.NodeSchedulingIneligible, 1, nil, false))
		}
	}

	in := c.count(c.place(job), nodeDatacenter)
	var got, even []int // the instances in each usable one, and before the placement
	for i, kind := range s.kind {
		if kind == "usable" {
			got, even = append(got, s.had[i]+in[name(i)]), append(even, s.had[i])
			placed += in[name(i)]
		}
	}
	// The most even result adds each to one of those with the fewest.
	for range placed {
		even[slices.Index(even, slices.Min(even))]++
	}
	slices.Sort(got) // which of those with the same number has one more makes no difference
	slices.Sort(even)
	for i := range got {
		misplaced += max(0, got[i]-even[i])
	}
	return placed, misplaced
}

// TestEvenSpread_RandomClusters: datacenters whose nodes are full, down, not eligible or filtered
// by a constraint make the others hardly less even. In 1200 clusters of this kind 8 of 100 new
// instances are not where the most even result has them, and 7 without such datacenters: bin
// packing has its part in the score. A formula in which each wide step between two counts
// takes half of the range that is left has 17, and one without a limit of the boost 32.
func TestEvenSpread_RandomClusters(t *testing.T) {
	ci.Parallel(t)

	var placed, misplaced, placedAlone, misplacedAlone int
	for seed := range 100 {
		s := newRandomSpread(seed)
		all, wrong := s.place(t, false)
		placed, misplaced = placed+all, misplaced+wrong
		all, wrong = s.place(t, true)
		placedAlone, misplacedAlone = placedAlone+all, misplacedAlone+wrong
	}
	part, alone := float64(misplaced)/float64(placed), float64(misplacedAlone)/float64(placedAlone)
	t.Logf("not where the most even result has them: %d of %d, %d of %d without the others", misplaced, placed, misplacedAlone, placedAlone)
	must.Less(t, 0.13, part)
	must.Less(t, 0.13, alone)
}

// TestEvenSpread_Affinity: an affinity to dc0 and an even spread both have an effect.
func TestEvenSpread_Affinity(t *testing.T) {
	ci.Parallel(t)

	for _, had := range [][]int{{0, 0, 0}, {10, 10, 10}} {
		got := evenSpreadCase{load: []float64{0.5, 0.5, 0.5}, had: had, more: 30, affinity: "dc0"}.result(t, 1)
		total := got[0] + got[1] + got[2]
		must.Between(t, total/3+2, got[0], total/2, must.Sprintf("%v", got))
		must.Between(t, got[1]-2, got[2], got[1]+2, must.Sprintf("%v", got))
	}
}

// TestEvenSpread_SimulationAgrees: the score of a node is the same in the simulation, which
// asks about one node, and in the scheduler. dc2 is without an instance.
func TestEvenSpread_SimulationAgrees(t *testing.T) {
	ci.Parallel(t)

	for _, ready := range []bool{true, false} {
		c := newScoreCluster(t, 1, 12, datacenters(3))
		job := scoreJob("web", 10, 50, 50)
		job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 50)}
		c.running(job, c.nodes[0], c.nodes[3], c.nodes[6], c.nodes[1])
		if !ready {
			for _, i := range []int{2, 5, 8, 11} {
				must.NoError(t, c.h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, c.h.NextIndex(), c.nodes[i].ID, structs.NodeStatusDown, 1, nil))
			}
		}
		snap, err := c.h.State.Snapshot()
		must.NoError(t, err)
		check, err := NewPlacementSim(testlog.HCLogger(t), snap).Group(job.Namespace, job.ID, "web")
		must.NoError(t, err)

		stack, _ := c.scoreStack(job)
		// 3 is 1 below 1. The range is 2, or 1 below 0 with an unused value
		want := map[int]float64{0: -0.5, 1: 0.5}
		if ready {
			want = map[int]float64{0: -1, 1: 0, 2: 1}
		}
		for i, boost := range want {
			shown, _ := scores(t, stack, job.TaskGroups[0], c.nodes[i])
			must.Eq(t, boost, shown["allocation-spread"], must.Sprintf("dc2 ready %v, node %d", ready, i))
			placement := check.On(c.nodes[i])
			must.True(t, placement.Feasible, must.Sprint(placement.Reason))
			must.Eq(t, boost, placement.Parts["allocation-spread"], must.Sprintf("simulation, dc2 ready %v, node %d", ready, i))
		}
	}
}

// TestEvenBoosts_Properties checks random counts, with and without a value that is unused.
func TestEvenBoosts_Properties(t *testing.T) {
	ci.Parallel(t)

	const seed = 3
	random := rand.New(rand.NewSource(seed))
	for range 20_000 {
		most := 1 + random.Intn(300)
		byValue := make(map[string]uint64)
		for i := range 1 + random.Intn(20) {
			byValue[strconv.Itoa(i)] = uint64(random.Intn(most + 1))
		}
		values := slices.Collect(maps.Keys(byValue))
		counts := slices.Compact(slices.Sorted(maps.Values(byValue)))
		unused := counts[0] == 0
		if unused {
			counts = counts[1:]
		}
		msg := must.Sprintf("seed %d: %v", seed, byValue)
		got := evenBoosts(byValue, values)
		if len(counts) == 0 {
			must.Eq(t, map[uint64]float64{0: 0}, got, msg)
			continue
		}
		must.MapLen(t, len(counts)+1, got, msg)
		must.Eq(t, 1, got[0], msg)
		if len(counts) == 1 {
			must.Eq(t, 0, got[counts[0]], msg)
		}
		steps, left := len(counts)-1, 2.0
		if unused {
			must.Eq(t, 0, got[counts[0]], msg) // 1 behind the unused one
			left = 1
		}
		for i, count := range counts {
			must.Between(t, -1, got[count], 1, msg)
			if i == 0 {
				continue
			}
			fall := got[counts[i-1]] - got[count]
			must.Positive(t, fall, msg)
			must.LessEq(t, 1+1e-9, fall, msg) // no more than what an affinity gives
			// A step that is not larger than an even part of the range is not cut
			full := 2 * float64(count-counts[i-1]) / float64(counts[i-1])
			if full <= min(1, left/float64(steps)) {
				must.InDelta(t, full, fall, 1e-9, msg)
			}
		}

		// Those without a ready node change nothing
		byValue["down"], byValue["not eligible"] = 7, 1000
		must.Eq(t, got, evenBoosts(byValue, values), msg)
	}
}

// TestEvenBoosts_OtherValues: other values, for example such with full nodes, leave the difference
// between two that are nearly even as it is.
func TestEvenBoosts_OtherValues(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		low, high uint64
		others    []uint64
	}{
		{20, 22, []uint64{0}},
		{20, 22, []uint64{3}},
		{20, 22, []uint64{5000}},
		{20, 22, []uint64{1, 3, 5}},
		{20, 22, []uint64{0, 1, 3, 5}},
		{20, 22, []uint64{1, 2, 3, 4, 5, 6}},
		{20, 22, []uint64{1, 2, 3, 4, 5, 6, 40, 90}},
		{2, 3, []uint64{50}}, // the largest step there is
		{1, 20, []uint64{0}},
		{1, 20, []uint64{300}},
	} {
		byValue := map[string]uint64{"low": tc.low, "high": tc.high}
		values := []string{"low", "high"}
		alone := evenBoosts(byValue, values)
		for i, count := range tc.others {
			name := strconv.Itoa(i)
			byValue[name] = count
			values = append(values, name)
		}
		got := evenBoosts(byValue, values)
		must.InDelta(t, alone[tc.low]-alone[tc.high], got[tc.low]-got[tc.high], 1e-9, must.Sprintf("%+v", tc))
	}
}
