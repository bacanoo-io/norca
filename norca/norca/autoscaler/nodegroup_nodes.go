// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// The nodes of a node group as the servers have them.

// groupNodes are the nodes of the node groups.
type groupNodes struct {
	// marked are the nodes that name their group in their meta (the nodes an
	// operator made), by the group.
	marked map[string][]*structs.Node

	// others are the nodes that name no group, by what they are. They are those
	// of a group none of whose nodes names it.
	others map[NodeGroupKey][]*structs.Node
}

func readGroupNodes(store *state.StateStore) (*groupNodes, error) {
	iter, err := store.Nodes(nil)
	if err != nil {
		return nil, err
	}
	res := &groupNodes{marked: map[string][]*structs.Node{}, others: map[NodeGroupKey][]*structs.Node{}}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		node := raw.(*structs.Node)
		if group := node.Meta[structs.NodeMetaNodeGroup]; group != "" {
			res.marked[group] = append(res.marked[group], node)
			continue
		}
		if node.Meta[structs.NodeMetaScaleStandby] != "" {
			continue // it stands by for groups, and is of none (nodegroup_standby.go)
		}
		key := NodeGroupKey{Pool: node.NodePool, Datacenter: node.Datacenter, Class: node.NodeClass}
		res.others[key] = append(res.others[key], node)
	}
	return res, nil
}

// of returns the nodes of a group, the newest first.
func (n *groupNodes) of(name string, key NodeGroupKey) []*structs.Node {
	nodes := n.marked[name]
	if len(nodes) == 0 {
		nodes = n.others[key]
	}
	slices.SortFunc(nodes, func(a, b *structs.Node) int { return cmp.Compare(b.CreateIndex, a.CreateIndex) })
	return nodes
}

// coreMHz returns the MHz of one core of the nodes; 0 when no node tells.
func coreMHz(nodes []*structs.Node) float64 {
	for _, node := range nodes {
		if node.NodeResources != nil && node.NodeResources.Cpu.TotalCpuCores > 0 {
			return float64(node.NodeResources.Cpu.CpuShares) / float64(node.NodeResources.Cpu.TotalCpuCores)
		}
	}
	return 0
}

// countReady returns how many of the nodes are ready.
func countReady(nodes []*structs.Node) int64 {
	var n int64
	for _, node := range nodes {
		if node.Status == structs.NodeStatusReady {
			n++
		}
	}
	return n
}

// deviceNode returns the node that stands for the devices of a new node of the
// group: the one with the most, the newest among equals; nil without a node.
func deviceNode(nodes []*structs.Node) *structs.Node {
	var best *structs.Node
	most := -1
	for _, node := range nodes {
		n := 0
		if node.NodeResources != nil {
			for _, device := range node.NodeResources.Devices {
				n += len(device.Instances)
			}
		}
		if n > most {
			best, most = node, n
		}
	}
	return best
}

// isReadySound reports whether the node is ready and nothing of it is broken.
func isReadySound(node *structs.Node) bool {
	return node.Status == structs.NodeStatusReady && isSound(node)
}

// isSound reports whether all drivers, devices and CSI plugins of the node are
// healthy. A node with a broken one says nothing about a new node.
func isSound(node *structs.Node) bool {
	for _, driver := range node.Drivers {
		if driver != nil && driver.Detected && !driver.Healthy {
			return false
		}
	}
	if node.NodeResources != nil {
		for _, device := range node.NodeResources.Devices {
			for _, instance := range device.Instances {
				if !instance.Healthy {
					return false
				}
			}
		}
	}
	for _, plugin := range node.CSINodePlugins {
		if plugin != nil && !plugin.Healthy {
			return false
		}
	}
	return true
}

// emptyFor returns for how long the node has been able to take work and has had
// none but that of system jobs, which run on every node; false when it has some, or
// takes none. A new leader counts from its first look.
func (d *demandRun) emptyFor(node *structs.Node) (time.Duration, bool) {
	if since, ok := d.empty[node.ID]; ok {
		return d.now.Sub(since), !since.IsZero()
	}
	since := time.Time{}
	if node.Ready() && !d.hasWork(node.ID) {
		since = d.now
		if first, ok := d.r.emptySince[node.ID]; ok {
			since = first
		}
	}
	d.empty[node.ID] = since
	return d.now.Sub(since), !since.IsZero()
}

// hasWork reports whether a service or batch allocation is on the node, also one
// that is about to stop.
func (d *demandRun) hasWork(nodeID string) bool {
	return d.hasAlloc(nodeID, func(alloc *structs.Allocation) bool { return !runsOnEveryNode(alloc) })
}

// hadWork reports whether a service or batch allocation runs or ran on the node.
func (d *demandRun) hadWork(nodeID string) bool {
	allocs, err := d.r.deps.State().AllocsByNode(nil, nodeID)
	return err == nil && slices.ContainsFunc(allocs, func(alloc *structs.Allocation) bool {
		return !runsOnEveryNode(alloc) && alloc.ClientStatus != structs.AllocClientStatusPending && alloc.ClientStatus != structs.AllocClientStatusFailed
	})
}

// runsSysbatch reports whether an allocation of a sysbatch job runs on the node.
func (d *demandRun) runsSysbatch(nodeID string) bool {
	return d.hasAlloc(nodeID, func(alloc *structs.Allocation) bool {
		return alloc.Job != nil && alloc.Job.Type == structs.JobTypeSysBatch
	})
}

// hasAlloc reports whether an allocation on the node that has not ended is one of
// those, or the allocations cannot be read.
func (d *demandRun) hasAlloc(nodeID string, isOne func(*structs.Allocation) bool) bool {
	allocs, err := d.r.deps.State().AllocsByNode(nil, nodeID)
	return err != nil || slices.ContainsFunc(allocs, func(alloc *structs.Allocation) bool {
		return !alloc.ClientTerminalStatus() && isOne(alloc)
	})
}

func runsOnEveryNode(alloc *structs.Allocation) bool {
	return alloc.Job != nil && (alloc.Job.Type == structs.JobTypeSystem || alloc.Job.Type == structs.JobTypeSysBatch)
}

// devicesFit reports whether the devices left on a virtual node are enough for the
// allocation. What the nodes of the group have is not known without a node, or when
// its nodes differ: then the devices do not count.
func (g *demandGroup) devicesFit(n *vnode, u Unplaced) bool {
	if u.Devices == nil || !g.countsDevices(u) {
		return true
	}
	if n.refused == u.Devices {
		return false
	}
	if n.devices == nil {
		n.devices = g.newDevices()
	}
	if !n.devices.Fits(u.Devices) {
		n.refused = u.Devices
		return false
	}
	return true
}

// newDevices returns the devices of a new node that the system jobs leave.
func (g *demandGroup) newDevices() *scheduler.NodeDevices {
	devices := scheduler.NewNodeDevices(g.deviceNode)
	for _, tg := range g.system {
		if scheduler.AsksForDevices(tg) {
			devices.Take(tg)
		}
	}
	return devices
}

// countsDevices reports whether an empty node of the group has the devices of the
// allocation, as far as its nodes tell.
func (g *demandGroup) countsDevices(u Unplaced) bool {
	if g.deviceNode == nil {
		return false
	}
	if known, ok := g.hasDevices[u.Devices]; ok {
		return known
	}
	suffice := g.newDevices().Fits(u.Devices)
	if g.hasDevices == nil {
		g.hasDevices = map[*structs.TaskGroup]bool{}
	}
	g.hasDevices[u.Devices] = suffice
	return suffice
}
