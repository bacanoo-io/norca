// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A check on the capacity of the cluster reads a mean of its window. Nodes that joined in it have
// their part of the work already, and the mean does not show that yet: it is laid on the nodes that
// are there now, so that a group does not ask again for what it just got.
func TestNodeGroupCheck_NodesJustJoined(t *testing.T) {
	ci.Parallel(t)
	type sample = [2]float64 // ready nodes, and how many of them are allocated
	before, after := sample{4, 3.6}, sample{6, 3.6}
	for _, tc := range []struct {
		name     string
		query    string
		samples  []sample
		change   func(nodes []*structs.Node)
		noPoints bool
		want     []int64
	}{
		{name: "no sample has the two that joined", samples: []sample{before, before, before, before}},
		{name: "one has them", samples: []sample{before, before, before, after}},
		{name: "half have them", samples: []sample{before, before, after, after}},
		{name: "all have them", samples: []sample{after, after, after, after}},
		{name: "the largest, and half have them", query: "&op=max", samples: []sample{before, before, after, after}},
		{name: "the load grew meanwhile", samples: []sample{before, before, {6, 5.4}, {6, 5.4}}, want: []int64{8}},
		{name: "the load is too high for all six", samples: []sample{{6, 5.4}, {6, 5.4}, {6, 5.4}, {6, 5.4}}, want: []int64{9}},
		{name: "one that joined takes no work", samples: []sample{{5, 3.6}, {5, 3.6}, {5, 3.6}, {5, 3.6}}, want: []int64{8},
			change: func(nodes []*structs.Node) {
				nodes[0].SchedulingEligibility = structs.NodeSchedulingIneligible
			}},
		{name: "a node of another class is not in the series", query: "&class=gpu", samples: []sample{{4, 3}, {4, 3}, {4, 3}, {4, 3}}, want: []int64{8},
			change: func(nodes []*structs.Node) {
				for i, node := range nodes {
					node.NodeClass = map[bool]string{true: "gpu", false: "cpu"}[i < 4]
				}
			}},
		{name: "a node that went is not laid on the others", samples: []sample{after, after, after, after},
			change: func(nodes []*structs.Node) { nodes[0].Status = structs.NodeStatusDown }},
		{name: "without the single samples the mean stays", samples: []sample{before, before, before, before}, noPoints: true, want: []int64{9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := nodeGroupSpec()
			spec["enforce"], spec["replicas"] = true, float64(6)
			spec["policy"].(map[string]any)["check"] = map[string]any{"allocated": map[string]any{
				"source": "norca", "query": "cluster.cpu_allocated?dc=dc-a" + tc.query, "query_window": "2m", "query_max_age": "10m",
				"strategy": map[string]any{"target-value": map[string]any{"target": float64(60)}},
			}}
			h, objects := nodeGroupHarness(t, spec)
			var nodes []*structs.Node
			for range 6 {
				node := mock.Node()
				node.Datacenter, node.NodePool = "dc-a", "workers"
				nodes = append(nodes, node)
			}
			if tc.change != nil {
				tc.change(nodes)
			}
			for i, node := range nodes {
				must.NoError(t, h.store.UpsertNode(structs.MsgTypeTestSetup, uint64(4100+i), node))
			}
			h.deps.GaugeHistory = func(metric string, _ map[string]string, _, _ time.Time) (float64, float64, int, error) {
				must.Eq(t, metricsstore.MetricClusterCPUAllocated, metric)
				sum, most := 0.0, 0.0
				for _, s := range tc.samples {
					sum, most = sum+s[1]/s[0]*100, max(most, s[1]/s[0]*100)
				}
				return sum / float64(len(tc.samples)), most, len(tc.samples), nil
			}
			h.deps.GaugePoints = func(metric string, _ map[string]string, _, _ time.Time) (map[int64]float64, error) {
				if tc.noPoints {
					return nil, fmt.Errorf("no samples")
				}
				points := map[int64]float64{}
				for i, s := range tc.samples {
					points[int64(i)] = s[1] / s[0] * 100
					if metric == metricsstore.MetricClusterNodesReady {
						points[int64(i)] = s[0]
					}
				}
				return points, nil
			}
			h.newRunner()

			must.NoError(t, evaluateNodeGroup(t, h))
			var got []int64
			for _, r := range objects.requests() {
				got = append(got, r.Replicas)
			}
			must.Eq(t, tc.want, got)
		})
	}
}
