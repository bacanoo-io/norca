// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"math"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// checkPoolCap returns the largest scale the checks of a node group may set
// within the limits of its pool: max_nodes for the groups of the pool together
// and max_step for one decision (review finding ASC-3). The blocked work and
// the headroom were held to them (demand.go, apply); the checks of the group
// went up to the group's own maximum. It returns math.MaxInt64 when the pool
// has no limit. It never returns less than the scale the group has: the
// limits hold a raise, not a scale down. degraded are the groups whose nodes are missing,
// as the last look at the blocked work found them.
func checkPoolCap(store *state.StateStore, cfg *NodeScalingConfig, group *structs.CustomObject, degraded map[string]string, now time.Time) int64 {
	ps := cfg.pool(asString(group.Spec["pool"]))
	if ps.MaxNodes <= 0 && ps.MaxStep <= 0 {
		return math.MaxInt64
	}
	spec := asInt(group.Spec["replicas"])
	capped := int64(math.MaxInt64)
	if ps.MaxStep > 0 {
		capped = spec + int64(ps.MaxStep)
	}
	if ps.MaxNodes > 0 {
		total, err := poolNodes(store, ps, asString(group.Spec["pool"]), degraded, now)
		if err != nil {
			return spec
		}
		capped = min(capped, spec+int64(ps.MaxNodes)-total)
	}
	return max(capped, spec)
}

// poolNodes counts the nodes of the node groups of a pool, each as the blocked work counts
// it (NodePoolScaling.counted).
func poolNodes(store *state.StateStore, ps NodePoolScaling, pool string, degraded map[string]string, now time.Time) (int64, error) {
	iter, err := store.CustomObjects(nil, structs.NodeScalingGroup, structs.NodeGroupKind,
		structs.AllNamespacesSentinel, state.SortDefault)
	if err != nil {
		return 0, err
	}
	var nodes *groupNodes // read once, and only when a group has nodes that are late
	var nodesErr error
	var total int64
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		obj := raw.(*structs.CustomObject)
		if obj.Deleting() || asString(obj.Spec["pool"]) != pool {
			continue
		}
		g := &demandGroup{spec: asInt(obj.Spec["replicas"]), ready: asInt(obj.Status["replicas"]), degraded: degraded[obj.Name],
			unable: unableReason(obj.Status), isStopped: stoppedReason(obj.Status) != ""}
		g.readWay(obj.Spec, obj.Status, now, func() []*structs.Node {
			if nodes == nil && nodesErr == nil {
				nodes, nodesErr = readGroupNodes(store)
			}
			if nodesErr != nil {
				return nil
			}
			return nodes.marked[obj.Name]
		})
		if nodesErr != nil {
			return 0, nodesErr
		}
		total += ps.counted(g)
	}
	return total, nil
}
