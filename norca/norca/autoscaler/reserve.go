// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The reserve for the loss of a datacenter. The headroom of a node group is
// measured against its own datacenter, so the capacity that replaces a lost
// datacenter is bought after the loss, and the work waits for machines. A
// pool with reserve_datacenter_loss keeps it ahead of time: every group
// keeps free the share it would get of the work of the other datacenter of
// the pool that carries the most, so the pool without any one of its
// datacenters still holds the allocated work. For n even datacenters that is
// 1/(n-1) more capacity.
//
// The reserve of a group is free capacity like its headroom in percent, and the
// larger of the two applies: it raises the scale ahead of the work (after the
// cooldown of the group) and keeps the scale down from taking it.
//
// No reserve is kept while a group of the pool is not healthy: a datacenter
// is lost then, the reserve is what its work is placed on, and buying
// another one for the datacenters that are left is not what was asked for.
// That holds from the first look that finds a group short of its nodes, not
// only once it counts as degraded: until then the gauges of the lost group
// still show the nodes it had and the others show its work on their free
// nodes, which reads as every group of the pool, the lost one included,
// being short of its reserve. Nor is one kept when the use of a group can't
// be read, or the pool is in one datacenter.

// nodeRounding is the difference in free nodes that is none: the free capacity comes from
// a mean of shares in percent, so exactly one free node can read as a little less.
const nodeRounding = 1e-6

// aheadWanted returns the free capacity the group keeps ahead of the work, in
// nodes, wherever it is: its headroom in percent of the nodes it has or its reserve
// for the loss of a datacenter, whichever is the most.
func (g *demandGroup) aheadWanted(nodes float64) float64 {
	return max(g.headPercent/100*nodes, g.reserve)
}

// keepsShare reports whether the group keeps free capacity, wherever it is.
func (g *demandGroup) keepsShare() bool {
	return g.headPercent > 0 || g.reserve > 0
}

// standing returns the nodes that stand ready for the work of the group, those that stand
// by for it first: nothing is broken on them, and nothing but system jobs runs there.
func (d *demandRun) standing(g *demandGroup, standby []*structs.Node) []*structs.Node {
	var out []*structs.Node
	for _, node := range slices.Concat(standby, g.members) {
		if node.Ready() && isSound(node) && !d.hasWork(node.ID) {
			out = append(out, node)
		}
	}
	return out
}

// aheadShort returns how many nodes the group is short of for its headroom and its reserve,
// and what it is short of. pending are the nodes on their way that no work was put on.
func (d *demandRun) aheadShort(g *demandGroup, pending int64) (add int64, reason string) {
	if g.headNodes > 0 {
		standing := int64(len(d.standing(g, g.standby)))
		add = max(g.headNodes-standing-pending, 0)
		reason = fmt.Sprintf("headroom: %d nodes stand ready (and %d on their way), %d wanted", standing, pending, g.headNodes)
	}
	// Without the gauges there is no guess.
	if g.keepsShare() && g.freeKnown {
		wanted := g.aheadWanted(g.freeNodes)
		if short := int64(math.Ceil(wanted - g.free - float64(pending) - nodeRounding)); short > add {
			add, reason = short, g.aheadReason(wanted, pending)
		}
	}
	return add, reason
}

// isStandbyBroken reports whether the nodes that were bought last are all broken, twice as
// many as the headroom is short of: the broken ones were replaced once, and more nodes of
// this group would only break too.
func (g *demandGroup) isStandbyBroken(short int64) bool {
	newest := int(max(short, g.headNodes)) * 2
	return len(g.members) >= newest && !slices.ContainsFunc(g.members[:newest], func(node *structs.Node) bool {
		return node.Status == structs.NodeStatusReady && isSound(node)
	})
}

// aheadReason says what the free capacity of the group is short of.
func (g *demandGroup) aheadReason(wanted float64, pending int64) string {
	what := "headroom"
	if g.reserve > 0 && wanted == g.reserve {
		what = "reserve for the loss of datacenter " + g.reserveFor
	}
	return fmt.Sprintf("%s: %.1f nodes free (and %d on their way), %.1f wanted", what, g.free, pending, wanted)
}

// countJoined adds the nodes to the free capacity of the groups that the gauges do not have yet. The
// gauges are a mean of the last minutes (groupUsage), and a node that joined does not count as on
// its way any more: in between it was in neither, and the headroom and the reserve were bought
// again. The nodes that were ready last are those that the mean lacks. Each counts by the part that
// is lacking, and with the room that it has now.
func (d *demandRun) countJoined() {
	for _, g := range d.groups {
		if !g.freeKnown {
			continue
		}
		since := map[string]time.Time{}
		var ready []*structs.Node
		for _, node := range g.members {
			if node.Ready() {
				ready = append(ready, node)
				since[node.ID] = readySince(node, d.now)
			}
		}
		lacking := float64(len(ready)) - g.freeNodes
		if lacking <= nodeRounding {
			continue
		}
		slices.SortStableFunc(ready, func(a, b *structs.Node) int { return since[b.ID].Compare(since[a.ID]) })
		for _, node := range ready {
			part := min(lacking, 1)
			if part <= 0 {
				break
			}
			g.freeNodes += part
			g.free += part * d.freeOn(g, []*structs.Node{node})
			lacking -= part
		}
	}
}

// setReserves sets the reserve of the groups of the pools that keep one.
func (d *demandRun) setReserves() {
	byPool := map[string][]*demandGroup{}
	for _, g := range d.groups {
		if d.cfg.pool(g.pool).ReserveDatacenterLoss {
			byPool[g.pool] = append(byPool[g.pool], g)
		}
	}
	for _, groups := range byPool {
		setGroupReserves(groups)
	}
}

// setGroupReserves sets the reserve of the enforced groups of a pool from these alone:
// a dry run gets no nodes, so it can hold no part of it, and its state is that of nodes
// nobody makes. What a dry run reports is its part if all groups were enforced.
func setGroupReserves(groups []*demandGroup) {
	enforced := slices.DeleteFunc(slices.Clone(groups), (*demandGroup).isDryRun)
	if len(enforced) < len(groups) {
		setPoolReserve(groups)
		for _, g := range enforced {
			g.reserve, g.reserveFor = 0, ""
		}
	}
	setPoolReserve(enforced)
}

// setPoolReserve sets the reserve of the groups of one pool: for each group
// the largest share it would get of the work of another datacenter, in its
// own nodes. The work of a datacenter that is lost is split between the
// groups of the others by their weights.
func setPoolReserve(groups []*demandGroup) {
	// With the sizes of the nodes the work is counted in CPU and memory, so
	// groups of different nodes can stand in for each other; without them in
	// nodes.
	isSized := true
	for _, g := range groups {
		if !g.isHealthy() || g.isShort || !g.freeKnown {
			return
		}
		isSized = isSized && g.sizeKnown
	}

	type load struct{ cpu, memory float64 }
	used := map[string]load{} // by datacenter
	var dcs []string
	for _, g := range groups {
		nodes := max(g.freeNodes-g.free, 0)
		l, seen := used[g.dc]
		if !seen {
			dcs = append(dcs, g.dc)
		}
		if isSized {
			l.cpu, l.memory = l.cpu+nodes*g.size.CPU, l.memory+nodes*g.size.Memory
		} else {
			l.cpu, l.memory = l.cpu+nodes, l.memory+nodes
		}
		used[g.dc] = l
	}
	if len(dcs) < 2 {
		return
	}

	for _, g := range groups {
		for _, lost := range dcs {
			if lost == g.dc {
				continue
			}
			var weights int64
			for _, other := range groups {
				if other.dc != lost {
					weights += other.weight
				}
			}
			l := used[lost]
			nodes := l.cpu
			if isSized {
				nodes = max(l.cpu/g.size.CPU, l.memory/g.size.Memory)
			}
			if share := nodes * float64(g.weight) / float64(weights); share > g.reserve {
				g.reserve, g.reserveFor = share, lost
			}
		}
	}
}
