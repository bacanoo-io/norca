// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The checks of a node group stay within the limits of its pool, max_nodes and
// max_step, as the blocked work does (review finding ASC-3: with max_nodes 3
// and max_step 1 a check raised a group of 2 to 4).
func TestNodeGroupCheck_PoolLimits(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		pool *NodePoolScaling
		want int64
	}{
		{"max_nodes and max_step", &NodePoolScaling{MaxNodes: 3, MaxStep: 1}, 3},
		{"max_step", &NodePoolScaling{MaxStep: 1}, 3},
		{"max_nodes", &NodePoolScaling{MaxNodes: 3}, 3},
		{"no limit", &NodePoolScaling{}, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := nodeGroupSpec() // replicas 2, max 10, target 50, fake metric 100: wants 4
			spec["enforce"] = true
			h, objects := nodeGroupHarness(t, spec)
			h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": tc.pool}}
			h.newRunner()
			must.NoError(t, evaluateNodeGroup(t, h))
			reqs := objects.requests()
			must.Len(t, 1, reqs)
			must.Eq(t, tc.want, reqs[0].Replicas)
		})
	}
}

// The checks of a group and the blocked work count the nodes of the pool alike, whatever
// keeps the nodes of another group away. With max_nodes 8 and 3 nodes in a, one node of b
// leaves room for 7, and its scale of 10 for none.
func TestNodeGroupCheck_CountsThePoolAsTheWork(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		conditions []any
		counts     string
		want       int64
	}{
		"stopped": {conditions: []any{map[string]any{"type": condJoinFailing, "status": "True", "reason": "TooManyFailures"}}, want: 7},
		"stopped, the scales count": {conditions: []any{map[string]any{"type": condJoinFailing, "status": "True", "reason": "TooManyFailures"}},
			counts: MaxNodesCountsSpec, want: 3},
		"no provider": {conditions: []any{map[string]any{"type": condProviderAvailable, "status": "False"}}, want: 7},
		"degraded":    {want: 7},
	} {
		t.Run(name, func(t *testing.T) {
			c := refusedCluster(t, "workers-a", "workers-b")
			c.h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": {MaxNodes: 8, MaxNodesCounts: tc.counts}}}
			c.h.newRunner()
			c.setWork(nil)
			c.setSpec("workers-a", "replicas", float64(3))
			c.setSpec("workers-b", "replicas", float64(10))
			c.setObserved("workers-b")
			c.objects.setStatus("workers-a", map[string]any{"replicas": float64(3)})
			c.objects.setStatus("workers-b", map[string]any{"replicas": float64(1), "joining": float64(0), "conditions": tc.conditions})
			c.looks(6)
			obj, err := c.h.store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-a")
			must.NoError(t, err)
			must.Eq(t, tc.want, checkPoolCap(c.h.store, c.h.cfg.NodeScaling, obj, *c.h.runner.degraded.Load(), c.h.clock.Now()))

			c.setWork(bigWork(9, "dc-a"))
			c.looks(1)
			must.Eq(t, tc.want, c.scale("workers-a"))
		})
	}
}
