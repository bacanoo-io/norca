// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"maps"
	"math/rand"
	"os"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// nodesUsedEnv makes TestSpread_NodesUsedTable run.
const nodesUsedEnv = "NORCA_SCHED_NODES_USED"

// nodesUsed is where the instances of a job went, as the mean of some clusters.
type nodesUsed struct {
	nodes float64 // nodes with an instance
	most  float64 // instances on the node with the most
	gap   float64 // difference between the datacenters with the most and with the fewest
}

// placeOnBusyNodes places a job of count instances on 60 nodes that run 90 allocations of
// other jobs, once for each seed from 0. With busier, half of the others are in dc0 only.
func placeOnBusyNodes(t *testing.T, seeds, dcs, count int, busier bool, preferences func(*structs.Job)) nodesUsed {
	t.Helper()
	const size, others = 60, 90
	var sum nodesUsed
	for seed := range seeds {
		random := rand.New(rand.NewSource(int64(seed)))
		c := newScoreCluster(t, seed+1, size, datacenters(dcs))
		for i := range others {
			n := random.Intn(size)
			if busier && i%2 == 0 {
				n -= n % dcs
			}
			other := scoreJob(fmt.Sprintf("o%d", i), 1, 100+random.Intn(900), 100+random.Intn(1500))
			c.running(other, c.nodes[n])
		}

		job := scoreJob("web", count, 100, 100)
		if preferences != nil {
			preferences(job)
		}
		placed := c.place(job)
		must.Len(t, count, placed)

		nodes := c.count(placed, nodeName)
		sum.nodes += float64(len(nodes))
		sum.most += float64(slices.Max(slices.Collect(maps.Values(nodes))))
		inDatacenter := c.count(placed, nodeDatacenter)
		fewest, largest := count, 0
		for i := range dcs {
			n := inDatacenter[fmt.Sprintf("dc%d", i)]
			fewest, largest = min(fewest, n), max(largest, n)
		}
		sum.gap += float64(largest - fewest)
	}
	n := float64(seeds)
	return nodesUsed{nodes: sum.nodes / n, most: sum.most / n, gap: sum.gap / n}
}

func evenOverDatacenters(job *structs.Job) {
	job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 50)}
}

func towardsDC0(job *structs.Job) {
	job.Affinities = []*structs.Affinity{{LTarget: "${node.datacenter}", RTarget: "dc0", Operand: "=", Weight: 50}}
}

// TestSpread_NodesUsed: an even spread leaves the instances of a group on nodes of their own
// while there is room. Here 10 instances use 10 nodes, and 30 use about 21. They used 5 and 4
// when the penalty for an instance on the node could raise the score. The limits are well
// between.
func TestSpread_NodesUsed(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct{ count, least int }{{10, 8}, {30, 13}} {
		got := placeOnBusyNodes(t, 5, 1, tc.count, false, evenOverDatacenters)
		must.GreaterEq(t, float64(tc.least), got.nodes, must.Sprintf("count %d: %+v", tc.count, got))
	}
}

// TestSpread_NodesUsedTable logs how many nodes a job uses with different preferences, to
// compare two versions of the scores. It checks nothing and takes about a minute:
//
//	NORCA_SCHED_NODES_USED=1 go test ./scheduler/ -run TestSpread_NodesUsedTable -v
//
// The clusters and the evaluations come from fixed seeds, so the same code gives the same table.
func TestSpread_NodesUsedTable(t *testing.T) {
	if os.Getenv(nodesUsedEnv) == "" {
		t.Skipf("set %s=1 to log the table", nodesUsedEnv)
	}

	const seeds = 30
	t.Logf("%-34s %5s %6s %12s %14s", "job", "count", "nodes", "most on one", "datacenter gap")
	for _, shape := range []struct {
		name        string
		dcs         int
		busier      bool
		preferences func(*structs.Job)
	}{
		{"no spread, 1 dc", 1, false, nil},
		{"even spread, 1 dc", 1, false, evenOverDatacenters},
		{"even spread, 3 dcs", 3, false, evenOverDatacenters},
		{"even spread, 3 dcs, dc0 busier", 3, true, evenOverDatacenters},
		{"targets 34/33/33, 3 dcs", 3, false, func(job *structs.Job) {
			job.Spreads = []*structs.Spread{targetSpread("${node.datacenter}", 50, map[string]uint8{"dc0": 34, "dc1": 33, "dc2": 33})}
		}},
		{"affinity to dc0, 3 dcs", 3, false, towardsDC0},
		{"even spread, affinity to dc0, 3 dcs", 3, false, func(job *structs.Job) {
			evenOverDatacenters(job)
			towardsDC0(job)
		}},
	} {
		for _, count := range []int{5, 10, 30} {
			got := placeOnBusyNodes(t, seeds, shape.dcs, count, shape.busier, shape.preferences)
			t.Logf("%-35s %4d %6.1f %12.1f %14.1f", shape.name, count, got.nodes, got.most, got.gap)
		}
	}
}
