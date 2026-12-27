// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Nodes that no provider made and that stand by for node groups. Such a node names the
// groups in its meta (structs.NodeMetaScaleStandby), in the configuration of its client or
// at run time, which takes the right node:write. While it is ready and eligible, in the
// pool and datacenter of a group,
//
//   - it counts for the minimum of the group, and for its headroom before a node of the
//     provider does. It counts for each of the groups that it names, and nothing is
//     divided: once work takes it, it is gone for all of them;
//   - the group can have no node of its own. Then blocked work buys one node, in one group,
//     and the rest once it is ready: the node that stands by can be other hardware;
//   - it is not a node of the group: it does not count for a maximum, and it is never
//     removed or replaced.
//
// The group buys its minimum as soon as the node is gone. A node of the provider goes again
// only after the other one was there for standbySteady without a break, so one that comes
// and goes does not lead to nodes that are bought and removed in turns. A leader counts that
// from when it first saw the node stand by. For those that it finds at its first look the
// events of the node say it (readySince), so nothing is kept for them, however many they are.

const (
	standbySteady = time.Hour
	// maxStandbyNames is how many names of groups are told as wrong, as anybody who may
	// write the meta of a node can make up any number.
	maxStandbyNames = 20
)

// readStandby returns the nodes that name node groups to stand by for, by the group.
func readStandby(store *state.StateStore) (map[string][]*structs.Node, error) {
	iter, err := store.Nodes(nil)
	if err != nil {
		return nil, err
	}
	out := map[string][]*structs.Node{}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		node := raw.(*structs.Node)
		list, ok := node.Meta[structs.NodeMetaScaleStandby]
		if !ok {
			continue
		}
		var names []string
		for name := range strings.SplitSeq(list, ",") {
			if name = strings.TrimSpace(name); name != "" && !slices.Contains(names, name) {
				names = append(names, name)
				out[name] = append(out[name], node)
			}
		}
	}
	return out, nil
}

// readySince returns since when the node has been ready without a break, as far as its events
// tell. When it went down or came back, was drained, or its eligibility changed is one of them.
// Where they do not go back that far it is a time after the right one, now at the latest.
func readySince(node *structs.Node, now time.Time) time.Time {
	var first, last time.Time // all of them are later than first
	for _, event := range node.Events {
		// One about the clock stays when later ones are gone, so it does not show how far they go back.
		if event.Subsystem == structs.NodeEventSubsystemClock {
			continue
		}
		if first.IsZero() || event.Timestamp.Before(first) {
			first = event.Timestamp
		}
		if event.Subsystem == structs.NodeEventSubsystemCluster || event.Subsystem == structs.NodeEventSubsystemDrain {
			last = later(last, event.Timestamp)
		}
	}
	if last.IsZero() {
		last = first
	}
	if last.IsZero() || last.After(now) {
		return now
	}
	return last
}

// wrongStandby says why the node can never stand by for a group of the pool and
// datacenter, "" when it can.
func wrongStandby(node *structs.Node, pool, dc string) string {
	switch {
	case node.Meta[structs.NodeMetaNodeGroup] != "":
		return "a provider made them"
	case node.NodePool != pool || node.Datacenter != dc:
		return "they are not in its node pool and datacenter"
	}
	return ""
}

// standsBy returns those of the nodes that stand by now for a group of the pool and
// datacenter.
func standsBy(nodes []*structs.Node, pool, dc string) []*structs.Node {
	return slices.DeleteFunc(slices.Clone(nodes), func(node *structs.Node) bool {
		return !node.Ready() || wrongStandby(node, pool, dc) != ""
	})
}

// takeStandby gives the groups the nodes that stand by for them, and tells which do not
// count.
func (d *demandRun) takeStandby(blocked map[string]string) error {
	store := d.r.deps.State()
	byGroup, err := readStandby(store)
	if err != nil {
		return err
	}
	for _, g := range d.groups {
		g.standby = standsBy(byGroup[g.name], g.pool, g.dc)
		g.steady = slices.DeleteFunc(slices.Clone(g.standby), func(node *structs.Node) bool {
			return g.waits.goOnFrom(waitStandby+node.ID, func() time.Time { return readySince(node, d.now) }) < standbySteady
		})
		if len(g.standby) > 0 && len(g.members) == 0 {
			// The gauges of its pool and datacenter are those of the other nodes there.
			g.free, g.freeNodes, g.freeKnown = 0, 0, true
		}
		if g.keepsShare() {
			g.free += d.freeOn(g, g.standby)
		}
	}
	return d.tellStandby(store, byGroup, blocked)
}

// tellStandby tells of the names that do not count. It names no node, as who may read node
// groups may have no right to read those; the log does.
func (d *demandRun) tellStandby(store *state.StateStore, byGroup map[string][]*structs.Node, blocked map[string]string) error {
	told := 0
	for _, name := range slices.Sorted(maps.Keys(byGroup)) {
		obj, err := store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", name)
		if err != nil {
			return err
		}
		byReason := map[string][]string{}
		for _, node := range byGroup[name] {
			reason := "there is no such group"
			if obj != nil {
				reason = wrongStandby(node, asString(obj.Spec["pool"]), asString(obj.Spec["datacenter"]))
			}
			if reason != "" {
				byReason[reason] = append(byReason[reason], node.Name)
			}
		}
		if len(byReason) == 0 {
			continue
		}
		if told++; told > maxStandbyNames {
			return nil
		}
		var parts []string
		for _, reason := range slices.Sorted(maps.Keys(byReason)) {
			parts = append(parts, fmt.Sprintf("%d nodes name the node group %s in %s and do not count for it: %s",
				len(byReason[reason]), name, structs.NodeMetaScaleStandby, reason))
		}
		id, text := "meta/"+name, strings.Join(parts, "; ")
		if d.r.told[id] != text {
			d.r.logger.Warn("nodes do not stand by for a node group that they name", "node_group", name, "nodes", byReason)
		}
		blocked[id] = text
	}
	return nil
}

// ownMin returns how many nodes of its own the group has at least, with so many nodes that
// stand by for it.
func (g *demandGroup) ownMin(standby []*structs.Node) int64 { return max(g.min-int64(len(standby)), 0) }

// besideStandby says in a reason that the group itself has fewer nodes than its minimum.
func (g *demandGroup) besideStandby() string {
	if len(g.standby) == 0 {
		return ""
	}
	return fmt.Sprintf(", %d of them stand by and are not of the group", len(g.standby))
}

// isFirst reports whether the next node of the group is the one that shows what its
// machines are: only nodes of other makes stand by.
func (g *demandGroup) isFirst() bool {
	return !g.hasNode && len(g.standby) > 0 && g.spec == 0 && g.brokenOwn == ""
}

// isFirstComing reports whether that node was asked for and nothing says that it does not
// come, or its operator tries it from time to time.
func (g *demandGroup) isFirstComing() bool {
	return !g.hasNode && len(g.standby) > 0 && g.spec > 0 && (g.degraded == "" && g.refused == "" || g.isStopped)
}

// freeOn returns the free capacity of the nodes, in nodes of the group.
func (d *demandRun) freeOn(g *demandGroup, nodes []*structs.Node) float64 {
	sum := 0.0
	for _, node := range nodes {
		if node.NodeResources == nil {
			continue
		}
		allocs, err := d.r.deps.State().AllocsByNode(nil, node.ID)
		if err != nil {
			continue
		}
		free := node.ComparableResources()
		free.Subtract(node.ComparableReservedResources())
		size := g.size
		if !g.sizeKnown {
			size = NodeSize{CPU: float64(free.Flattened.Cpu.CpuShares), Memory: float64(free.Flattened.Memory.MemoryMB)}
		}
		for _, alloc := range allocs {
			if !alloc.ClientTerminalStatus() && alloc.AllocatedResources != nil {
				free.Subtract(alloc.AllocatedResources.Comparable())
			}
		}
		if size.CPU > 0 && size.Memory > 0 {
			sum += max(min(float64(free.Flattened.Cpu.CpuShares)/size.CPU, float64(free.Flattened.Memory.MemoryMB)/size.Memory), 0)
		}
	}
	return sum
}
