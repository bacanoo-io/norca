// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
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

// TestEvenSpread_UselessDatacenter: a third datacenter that takes nothing does not change how
// the instances are placed in the others, of which dc1 is fuller. It makes no difference
// why it takes nothing, nor how many it has.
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
		} {
			got := tc.result(t, 1)
			must.Between(t, want[0]-1, got[0], want[0]+1, must.Sprintf("%s: %v, and %v without it", tc.name, got, want))
		}
	}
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
		// 3 beside 1 falls by half of the range, which is 2, or 1 with an unused value
		want := map[int]float64{0: -0.5, 1: 0.5}
		if ready {
			want = map[int]float64{0: -0.5, 1: 0, 2: 1}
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

// TestEvenBoosts_Properties checks random counts, with and without a value that is unused and
// could take an allocation.
func TestEvenBoosts_Properties(t *testing.T) {
	ci.Parallel(t)

	const seed = 3
	random := rand.New(rand.NewSource(seed))
	for range 20_000 {
		most := 1 + random.Intn(300)
		byValue := make(map[string]uint64)
		for i := range 1 + random.Intn(8) {
			byValue[strconv.Itoa(i)] = uint64(random.Intn(most + 1))
		}
		counts := slices.Compact(slices.Sorted(maps.Values(byValue)))
		if counts[0] == 0 {
			counts = counts[1:]
		}
		for _, unused := range []bool{false, true} {
			msg := must.Sprintf("seed %d: %v, unused %v", seed, byValue, unused)
			got := evenBoosts(byValue, unused)
			must.MapLen(t, len(counts)+1, got, msg)
			if len(counts) == 0 {
				must.Eq(t, 0, got[0], msg)
				continue
			}
			must.Eq(t, 1, got[0], msg)
			if len(counts) == 1 {
				must.Eq(t, 0, got[counts[0]], msg)
			}
			if unused {
				must.LessEq(t, 0, got[counts[0]], msg) // at least 1 behind the unused one
			}
			for i, count := range counts {
				must.Between(t, -1, got[count], 1, msg)
				if i > 0 {
					fall := got[counts[i-1]] - got[count]
					must.Positive(t, fall, msg)
					must.LessEq(t, 1, fall, msg) // no more than what an affinity gives
				}
			}
		}
	}
}

// TestEvenBoosts_ThirdValue: a third value changes the difference between two others only when it
// has fewer and the two are far apart, and then it leaves half of it or more.
func TestEvenBoosts_ThirdValue(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct{ low, high, third uint64 }{
		{20, 21, 0}, {20, 21, 1}, {20, 21, 3}, {20, 21, 19}, {20, 21, 22}, {20, 21, 60}, {20, 21, 5000},
		{20, 24, 0}, {20, 24, 1}, {20, 24, 5000},
		{5, 6, 1}, {5, 6, 100},
		{2, 3, 0}, {2, 3, 1}, {2, 3, 50},
		{1, 20, 0}, {1, 20, 300}, {3, 20, 1},
	} {
		difference := func(byValue map[string]uint64, unused bool) float64 {
			got := evenBoosts(byValue, unused)
			return got[tc.low] - got[tc.high]
		}
		alone := difference(map[string]uint64{"a": tc.low, "b": tc.high}, false)
		three := map[string]uint64{"a": tc.low, "b": tc.high, "c": tc.third}
		with := difference(three, false)
		msg := must.Sprintf("%+v: %v alone, %v with the third", tc, alone, with)
		must.Between(t, alone/2-1e-9, with, alone+1e-9, msg)
		if tc.third == 0 || tc.third > tc.high || alone <= 0.5 {
			must.InDelta(t, alone, with, 1e-9, msg)
		}
		// An unused value that is ready and full
		three["c"] = 0
		must.Between(t, alone/2-1e-9, difference(three, true), alone+1e-9, msg)
	}
}
