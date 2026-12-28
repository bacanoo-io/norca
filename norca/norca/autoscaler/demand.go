// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	glob "github.com/ryanuber/go-glob"
)

// The blocked work trigger of node scaling. Work that cannot be placed for
// want of capacity (the blocked evaluations of the leader) is packed into
// virtual nodes of the node groups that could take it, and spec.replicas of
// those groups is raised by the number of nodes the work needs, less the
// nodes that were already asked for and have not joined yet. Which group of a
// pool gets a piece of the work is the expander's choice. The work is not
// held back by the cooldown of a group (the cooldown holds the ahead-of-time
// checks); the rate limit and the oscillation guard of the executor apply.

const (
	// DefaultNodeScalingInterval is how often the blocked work is looked at.
	DefaultNodeScalingInterval = 30 * time.Second

	ExpanderSpread   = "spread"
	ExpanderFill     = "fill"
	ExpanderPriority = "priority"
	ExpanderWeighted = "weighted"

	// maxDemandUnits bounds the allocations placed one by one in a cycle.
	maxDemandUnits = 5000

	checkBlockedDemand = "blocked-demand"
	checkHeadroom      = "headroom"
	checkSchedule      = "schedule"
)

// NodeScalingConfig are the settings of node scaling that concern the groups
// of a pool together, or the whole region.
type NodeScalingConfig struct {
	// Expander chooses the group of a pool that grows for work that can go
	// to several: spread (default), fill, priority or weighted.
	Expander string

	// Interval is how often the blocked work is looked at.
	Interval time.Duration

	// Pools overrides the settings of a node pool.
	Pools map[string]*NodePoolScaling
}

// NodePoolScaling are the settings of one node pool.
type NodePoolScaling struct {
	Expander string
	// MaxNodes is the largest number of nodes of the groups of the pool
	// (0: no limit), MaxStep the nodes added to the pool by one decision
	// (0: no limit).
	MaxNodes int
	MaxStep  int

	// MaxNodesCounts says what counts against MaxNodes. MaxNodesCountsReady
	// (the default): spec.replicas of every group, but of a group that is
	// not healthy only the nodes it has (ready or joining), so that the
	// nodes of a lost datacenter do not keep the others from growing into
	// their place. MaxNodesCountsSpec: spec.replicas of every group, always:
	// a strict cap on what is paid for.
	MaxNodesCounts string

	// Balance makes the scale down of the pool lower the group that is
	// furthest above its share when a group is unneeded
	// (scaledown_balance.go). Nil is on. With the expanders fill and priority the
	// groups have an order and no shares: then there is no balance to keep.
	Balance *bool

	// ReserveDatacenterLoss makes the groups of the pool keep free what the
	// work of another datacenter of the pool would need of them, so the pool
	// holds its work without any one of its datacenters (reserve.go).
	ReserveDatacenterLoss bool
}

// The values of NodePoolScaling.MaxNodesCounts.
const (
	MaxNodesCountsReady = "ready"
	MaxNodesCountsSpec  = "spec"
)

// balance reports whether the scale down of the pool keeps its balance.
func (p NodePoolScaling) balance() bool {
	hasShares := p.Expander != ExpanderFill && p.Expander != ExpanderPriority
	return hasShares && (p.Balance == nil || *p.Balance)
}

// counted returns the nodes of a group that count against the pool's
// MaxNodes, for the blocked work and for the checks of the groups.
func (p NodePoolScaling) counted(g *demandGroup) int64 {
	if g.isHealthy() || p.MaxNodesCounts == MaxNodesCountsSpec {
		return g.spec
	}
	return min(g.spec, g.ready+g.joining)
}

func validExpander(s string) bool {
	switch s {
	case "", ExpanderSpread, ExpanderFill, ExpanderPriority, ExpanderWeighted:
		return true
	}
	return false
}

// pool returns the settings of a pool with the defaults of the region.
func (c *NodeScalingConfig) pool(name string) NodePoolScaling {
	res := NodePoolScaling{Expander: ExpanderSpread}
	if c != nil {
		if c.Expander != "" {
			res.Expander = c.Expander
		}
		if p := c.Pools[name]; p != nil {
			if p.Expander != "" {
				res.Expander = p.Expander
			}
			res.MaxNodes, res.MaxStep = p.MaxNodes, p.MaxStep
			res.MaxNodesCounts, res.Balance = p.MaxNodesCounts, p.Balance
			res.ReserveDatacenterLoss = p.ReserveDatacenterLoss
		}
	}
	return res
}

func (c *NodeScalingConfig) interval() time.Duration {
	if c != nil && c.Interval > 0 {
		return c.Interval
	}
	return DefaultNodeScalingInterval
}

// groupPacking is the work that a packing gave to a group (demand_pack.go).
type groupPacking struct {
	// nodes are the virtual nodes of the work: the nodes already on their
	// way come first, empty, and a node is opened when the work does not
	// fit the ones there are. bucket is the work given to the group.
	nodes  []vnode
	bucket []Unplaced
	// openedFor is the work a node was opened for, not that which only shares
	// one.
	openedFor map[blockedWork]openedWork
	// projected is the number of nodes the group would have with the work.
	projected int64
}

// demandGroup is a NodeGroup as the blocked work trigger sees it.
type demandGroup struct {
	policy *structs.ScalingPolicy
	name   string
	pool   string
	dc     string

	spec     int64 // spec.replicas
	ready    int64
	pending  int64 // asked for and not joined yet
	joining  int64 // of those, the ones that have a machine
	late     int64 // nodes that have a machine and did not join in their time (readWay)
	min, max int64 // with the active windows of spec.schedule
	hasNode  bool  // a node of it is ready, and shows what its machines are

	// standby are the nodes that no provider made and that stand by for the group, and
	// steady those that have for a while (nodegroup_standby.go).
	standby, steady []*structs.Node

	windows  string // the active windows that changed min or max
	priority int64
	weight   int64

	// spill lets work of a job that may run in any node pool ("all") grow
	// this group, whatever its pool is.
	spill bool
	class string // node_class

	// unable says why no machine can be made for the group, and degraded
	// why its nodes are missing (nodegroup_health.go); "" for a healthy
	// group.
	unable   string
	degraded string
	// refused says why nobody makes the nodes the group asks for, and isStopped that it
	// is because they did not join (nodegroup_refused.go).
	refused   string
	isStopped bool
	refusal   *refusal // kept in the status
	isUnmade  bool     // nobody makes its nodes at this look
	waits     *waits   // nodegroup_waits.go
	// turn is its place among the groups whose nodes do not come (nodegroup_turn.go).
	turn turn
	// isShort says that fewer than half of the nodes the group should have
	// are ready at this look, for however short a time: degraded is the
	// same after unreadyAfter. It is true as soon as the servers have the
	// nodes down, before the operator of the group reports it.
	isShort bool

	size      NodeSize
	sizeKnown bool
	// room is what the system jobs leave of the size to other work, and system
	// their task groups (nodegroup_system.go).
	room   NodeSize
	system []*structs.TaskGroup
	// systemExclusive is what they take that a node has once only.
	systemExclusive []string
	// mark stands for what an empty node of the group is (nodegroup_no_place.go).
	mark string
	// coreMHz is the MHz of one core of the group's nodes, for the work
	// that reserves cores; 0 when it is not known.
	coreMHz float64

	// The headroom: this many nodes that stand ready without work, and free
	// capacity worth this share of the nodes the group has. free is the
	// capacity that the cluster gauges show, in nodes.
	headNodes   int64
	headPercent float64
	hasStandby  bool // the group or one of its windows names a headroom
	free        float64
	freeNodes   float64 // ready, eligible nodes the free capacity is in
	freeKnown   bool

	// reserve is the free capacity the group keeps for the loss of another
	// datacenter of its pool, in nodes, and reserveFor that datacenter
	// (reserve.go); zero when the pool keeps none.
	reserve    float64
	reserveFor string

	groupPacking

	// decision is status.decision of the group: what the last raise of the
	// scale was made for, until its nodes are ready. raisedDoc is
	// status.raisedFor (demand_raised.go), noPlaceDoc status.noPlaceFor.
	decision   map[string]any
	raisedDoc  []any
	noPlaceDoc []any
	template   string // what decides its new nodes (demand_raised.go)
	// brokenOwn says why the group gets no node for work, after its own ones were broken or
	// did not join (nodegroup_unseen.go), and repair what its operator says of the nodes
	// that are down.
	brokenOwn, repair string
	// slow is how many nodes the operator no longer counts as joining, as they take long.
	slow int64

	// members are the nodes of the group, the newest first, and memberIDs their
	// CreateIndex by the ID once they were asked for. deviceNode stands for the devices of a
	// new node, and hasDevices says whether they are enough for a task group.
	members    []*structs.Node
	missing    []*structs.Node // those that heard took out of members
	memberIDs  map[string]uint64
	deviceNode *structs.Node
	hasDevices map[*structs.TaskGroup]bool

	// The scale down (scaledown.go): the scale_down block, the veto of the
	// operator, whether blocked work could use the group or raised it in
	// this look, and whether the operator reports the ready nodes.
	down           scaleDownSpec
	veto           bool
	vetoUntil      time.Time
	vetoMsg        string
	demanded       bool
	raised         bool
	statusReplicas bool

	// followsList says that the operator takes a node of status.scaleDownNodes, letGo
	// are the nodes for it, and heldMsg is the message of the condition ScaleDownHeld
	// (scaledown_nodes.go).
	followsList bool
	letGo       []*structs.Node
	heldMsg     string

	// hasMachine are the IDs of the nodes that the operator has a machine of, nil when its
	// status does not list its machines.
	hasMachine map[string]bool
}

// vnode is a virtual node: the room that is left on it, whether any work was
// put on it, and whether it holds work that can't share a node with its own
// kind (distinct_hosts, a static port).
type vnode struct {
	free      NodeSize
	used      bool
	exclusive []string // what the allocations on it take that a node has once only

	// devices are those left on it, nil until work asks for one. refused is the
	// task group that they were last too few for.
	devices *scheduler.NodeDevices
	refused *structs.TaskGroup
}

// isHealthy reports whether machines can be made for the group, join, and come to serve.
func (g *demandGroup) isHealthy() bool {
	return g.unable == "" && g.degraded == "" && !g.isStopped
}

// startPacking drops the work of the group.
func (g *demandGroup) startPacking() {
	g.groupPacking = groupPacking{projected: g.spec}
	g.openNodes()
}

// isDryRun reports whether the group only reports what it would do.
func (g *demandGroup) isDryRun() bool {
	return g.policy.Target[targetKeyDryRun] == "true"
}

// openNodes opens a virtual node for each of the nodes on their way, once
// the size of a node is known: the work is placed on them first, so it is not
// asked for twice when it is split in another way than in the last look.
func (g *demandGroup) openNodes() {
	if !g.sizeKnown {
		return
	}
	for range g.pending {
		g.nodes = append(g.nodes, vnode{free: g.room})
	}
}

// key is what a new node of the group would be.
func (g *demandGroup) key() NodeGroupKey {
	return NodeGroupKey{Pool: g.pool, Datacenter: g.dc, Class: g.class}
}

// sized returns the allocation with the cores it reserves counted in its CPU,
// with the MHz of a core of the group's nodes.
func (g *demandGroup) sized(u Unplaced) Unplaced {
	u.CPU += float64(u.Cores) * g.coreMHz
	return u
}

// fitIndex returns the virtual node the allocation fits, -1 if none.
func (g *demandGroup) fitIndex(u Unplaced) int {
	u = g.sized(u)
	for i := range g.nodes {
		n := &g.nodes[i]
		if haveCommon(u.Exclusive, n.exclusive) {
			continue
		}
		if u.CPU <= n.free.CPU && u.Memory <= n.free.Memory && u.Disk <= n.free.Disk && g.devicesFit(n, u) {
			return i
		}
	}
	return -1
}

// place puts the allocation on a virtual node, and reports whether that is a new one.
func (g *demandGroup) place(u Unplaced) bool {
	i := g.fitIndex(u)
	isNew := i < 0
	if isNew {
		g.nodes = append(g.nodes, vnode{free: g.room})
		i = len(g.nodes) - 1
	}
	n := &g.nodes[i]
	cpu := g.sized(u).CPU
	n.free = NodeSize{n.free.CPU - cpu, n.free.Memory - u.Memory, n.free.Disk - u.Disk}
	n.used = true
	n.exclusive = append(n.exclusive, u.Exclusive...)
	if u.Devices != nil && g.devicesFit(n, u) && n.devices != nil {
		n.devices.Take(u.Devices)
	}
	g.bucket = append(g.bucket, u)
	g.projected = g.spec + g.opened()
	return isNew
}

// opened is the number of nodes the work opened beyond those on their way.
func (g *demandGroup) opened() int64 {
	return max(int64(len(g.nodes))-g.pending, 0)
}

// pendingFree is the number of nodes on their way that no work was put on.
func (g *demandGroup) pendingFree() int64 {
	var n int64
	for i := int64(0); i < g.pending && i < int64(len(g.nodes)); i++ {
		if !g.nodes[i].used {
			n++
		}
	}
	return n
}

// readDemandGroups returns the enabled NodeGroups of the built-in engine.
func (r *runner) readDemandGroups(now time.Time) ([]*demandGroup, error) {
	store := r.deps.State()
	policies, _, err := nodeGroupPolicies(nil, store)
	if err != nil {
		return nil, err
	}
	nodes, err := readGroupNodes(store)
	if err != nil {
		return nil, err
	}
	system, err := readSystemWork(store)
	if err != nil {
		return nil, err
	}
	tries := r.readTries(store, policies, now)
	var groups []*demandGroup
	for _, p := range policies {
		if !r.isBuiltinPolicy(p) {
			continue
		}
		name := p.Target[structs.ScalingTargetNodeGroup]
		obj, err := store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", name)
		if err != nil || obj == nil {
			continue
		}
		spec, status := obj.Spec, obj.Status
		g := &demandGroup{
			policy:   p,
			name:     name,
			pool:     asString(spec["pool"]),
			dc:       asString(spec["datacenter"]),
			spec:     asInt(spec["replicas"]),
			priority: asInt(spec["priority"]),
			weight:   max(asInt(spec["weight"]), 1),
		}
		bounds, err := nodeGroupBounds(spec, now)
		switch {
		case err != nil && r.badWindows[name] != err.Error():
			r.badWindows[name] = err.Error()
			r.logger.Warn("node group window left out", "node_group", name, "error", err)
		case err == nil:
			delete(r.badWindows, name)
		}
		g.min, g.max, g.windows = bounds.min, bounds.max, bounds.windows
		g.headNodes, g.headPercent, g.hasStandby = bounds.headNodes, bounds.headPercent, bounds.hasStandby
		g.spill, _ = spec["spill"].(bool)
		g.class = asString(spec["node_class"])
		g.decision = asMap(status[decisionKey])
		g.raisedDoc, _ = status[raisedForKey].([]any)
		g.noPlaceDoc, _ = status[noPlaceForKey].([]any)
		g.template = templateOf(spec)
		g.members = nodes.of(name, g.key())
		g.deviceNode = deviceNode(g.members)

		// The nodes the group has: as the operator reports them, or, when
		// none does, the ready nodes of the cluster gauges.
		down, err := scaleDownOf(spec)
		if err != nil {
			r.logger.Debug("node group not lowered, its scale_down block can't be read", "node_group", name, "error", err)
		}
		g.down = down
		g.veto, g.vetoUntil, g.vetoMsg = scaleDownVeto(status)
		g.followsList, g.heldMsg = followsList(status), heldMessage(status)
		g.hasMachine = nodesWithMachine(status)

		if v, ok := status["replicas"]; ok {
			g.ready = asInt(v)
			g.statusReplicas = true
		} else if n, ok := r.readyNodes(p, now); ok {
			g.ready = n
		} else {
			r.logger.Debug("node group left alone, its ready nodes are not known", "node_group", name)
			continue
		}
		g.readWay(spec, status, now, func() []*structs.Node { return nodes.marked[name] })
		g.pending = g.joining
		g.slow = slowNodes(status)
		g.waits = r.waitsOf(g, obj, now)
		g.readMissing(obj, tries, now)
		if isReplacing(status) {
			// Its nodes come one after the other: work waits for them, and
			// brings no others beside them.
			g.pending = max(g.pending, g.spec-g.ready)
		}
		g.unable = unableReason(status)
		g.degraded = degradedReason(g)
		g.repair = repairReason(status)
		g.hasNode = g.ready > 0 && countReady(g.members) > 0
		// The servers know that the nodes of a group went down before its
		// operator reports fewer of them, and the work of those nodes is
		// already on its way to the others.
		if marked := nodes.marked[g.name]; len(marked) > 0 {
			g.isShort = g.isShort || countReady(marked)*2 < g.spec-g.joining
			g.coreMHz = coreMHz(marked)
		}

		// The size of a node: what the operator reports, or what the spec
		// says by hand, less the reserved resources.
		if alloc := asMap(status["allocatable"]); asInt(alloc["cpu"]) > 0 && asInt(alloc["memory"]) > 0 {
			g.size = NodeSize{CPU: float64(asInt(alloc["cpu"])), Memory: float64(asInt(alloc["memory"])), Disk: diskOf(alloc["disk"], 0)}
			g.sizeKnown = true
		} else if node := asMap(spec["node"]); node != nil {
			if capc := asMap(node["capacity"]); asInt(capc["cpu"]) > 0 && asInt(capc["memory"]) > 0 {
				res := asMap(node["reserved"])
				g.size = NodeSize{
					CPU:    float64(asInt(capc["cpu"]) - asInt(res["cpu"])),
					Memory: float64(asInt(capc["memory"]) - asInt(res["memory"])),
					Disk:   diskOf(capc["disk"], asInt(res["disk"])),
				}
				g.sizeKnown = g.size.CPU > 0 && g.size.Memory > 0
			}
		}
		r.warnDiskUnknown(g)
		if g.headPercent > 0 || r.cfg.NodeScaling.pool(g.pool).ReserveDatacenterLoss {
			g.freeNodes, g.free, g.freeKnown = r.freeCapacity(p, now)
		}
		g.takeSystemWork(system)
		g.startPacking()
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].name < groups[j].name })
	return groups, nil
}

// joiningNodes returns the nodes of the group that have a machine and are to join, as its
// operator reports them, or all that are missing.
func joiningNodes(status map[string]any, g *demandGroup) int64 {
	if v, ok := status["joining"]; ok {
		return asInt(v)
	}
	return max(g.spec-g.ready, 0)
}

// readyNodes reads the ready nodes of the group's datacenter, pool and class
// from the cluster gauges. When they can't be read the last count that could
// be is used; it is false when there is none, and the group is left alone:
// without the nodes the group has, the nodes on their way can't be told, and
// the same work would be asked for again.
func (r *runner) readyNodes(p *structs.ScalingPolicy, now time.Time) (int64, bool) {
	name := p.Target[structs.ScalingTargetNodeGroup]
	if r.deps.GaugeHistory != nil {
		labels := map[string]string{
			"dc":    p.Target[TargetConfigKeyDatacenter],
			"pool":  p.Target[TargetConfigKeyPool],
			"class": p.Target[TargetConfigKeyNodeClass],
		}
		avg, _, samples, err := r.deps.GaugeHistory(metricsstore.MetricClusterNodesReady, labels, now.Add(-clusterQueryWindow), now)
		if err == nil && samples > 0 {
			n := int64(avg + 0.5)
			r.readySeen[name] = n
			return n, true
		}
	}
	n, ok := r.readySeen[name]
	return n, ok
}

// freeCapacity reads the free capacity of the group from the cluster gauges:
// the ready, eligible nodes of its datacenter, pool and class, and how many
// of them are free, in nodes. It is false when the gauges can't be read.
func (r *runner) freeCapacity(p *structs.ScalingPolicy, now time.Time) (ready, free float64, ok bool) {
	nodes, share, ok := r.groupUsage(p, now)
	return nodes, nodes * (1 - share), ok
}

// groupUsage reads the ready, eligible nodes of the group's datacenter, pool and
// class from the cluster gauges, and their allocated share (the scarcer of
// CPU and memory, 0 to 1). It is false when the gauges can't be read.
//
// The gauges of the group's own nodes (those that name it in their meta) are
// read first. The gauges of its datacenter, pool and class, which other
// groups of the same three and nodes no group made share, are for a group
// none of whose nodes is marked.
//
// The allocated nodes are counted for each interval, and then the mean is taken: the
// mean of the nodes times the mean of their share is more than what is allocated while
// a node joins or goes. The other groups of the pool take their reserve from it, so
// one of them got a node for work that is not there.
func (r *runner) groupUsage(p *structs.ScalingPolicy, now time.Time) (nodes, share float64, ok bool) {
	from := now.Add(-clusterQueryWindow)
	usage := func(labels map[string]string, nodesMetric, cpuMetric, memoryMetric string) (float64, float64, bool) {
		ready, ok1 := r.gaugePoints(nodesMetric, labels, from, now)
		cpu, ok2 := r.gaugePoints(cpuMetric, labels, from, now)
		memory, ok3 := r.gaugePoints(memoryMetric, labels, from, now)
		if !ok1 || !ok2 || !ok3 {
			return 0, 0, false
		}
		var sum, usedCPU, usedMemory float64
		n := 0
		for at, count := range ready {
			c, hasCPU := cpu[at]
			m, hasMemory := memory[at]
			if !hasCPU || !hasMemory {
				continue
			}
			sum, usedCPU, usedMemory, n = sum+count, usedCPU+count*c/100, usedMemory+count*m/100, n+1
		}
		switch {
		case n == 0:
			return 0, 0, false
		case sum <= 0:
			return 0, 0, true
		}
		return sum / float64(n), min(max(usedCPU, usedMemory)/sum, 1), true
	}

	own := map[string]string{"group": p.Target[structs.ScalingTargetNodeGroup]}
	if nodes, share, ok := usage(own, metricsstore.MetricNodeGroupNodesReady,
		metricsstore.MetricNodeGroupCPUAllocated, metricsstore.MetricNodeGroupMemoryAllocated); ok {
		return nodes, share, true
	}
	shared := map[string]string{
		"dc":    p.Target[TargetConfigKeyDatacenter],
		"pool":  p.Target[TargetConfigKeyPool],
		"class": p.Target[TargetConfigKeyNodeClass],
	}
	return usage(shared, metricsstore.MetricClusterNodesReady,
		metricsstore.MetricClusterCPUAllocated, metricsstore.MetricClusterMemoryAllocated)
}

// gaugePoints reads the intervals of a gauge, and is false when there is none.
func (r *runner) gaugePoints(metric string, labels map[string]string, from, to time.Time) (map[int64]float64, bool) {
	switch {
	case r.deps.GaugePoints != nil:
		points, err := r.deps.GaugePoints(metric, labels, from, to)
		return points, err == nil && len(points) > 0
	case r.deps.GaugeHistory != nil:
		avg, _, samples, err := r.deps.GaugeHistory(metric, labels, from, to)
		return map[int64]float64{to.Unix(): avg}, err == nil && samples > 0
	}
	return nil, false
}

// demandItem is the blocked work of one task group, with the datacenters it
// could go to.
type demandItem struct {
	Unplaced
	pool string
	dcs  []string

	// isClosed says that no node is asked for in this look, whatever the groups
	// are, and isReportOnly that only dry runs could take the work.
	isClosed     bool
	isReportOnly bool
}

// mayRunIn reports whether the work may run in a datacenter: one it was
// reported in, or one the datacenters of its job name or match. The second
// lets a datacenter without nodes grow for a job that names it by a pattern
// (the default of a job is "*").
func (d *demandItem) mayRunIn(dc string) bool {
	if slices.Contains(d.dcs, dc) {
		return true
	}
	for _, pattern := range d.Datacenters {
		if glob.Glob(pattern, dc) {
			return true
		}
	}
	return false
}

// isFor reports whether the group is one of those that the work may use. A job of a node
// pool uses the groups of that pool. A job that may run in any pool ("all") uses the
// groups that allow it with spill: by default work does not grow the groups of pools it was
// not meant for.
func (d *demandItem) isFor(g *demandGroup) bool {
	return d.mayRunIn(g.dc) && (g.pool == d.pool || d.pool == structs.NodePoolAll && g.spill)
}

// collectDemandItems merges the demand by datacenter and pool into one item
// per task group: the same work is reported in each datacenter it could use,
// but it is placed once.
func collectDemandItems(demand map[[2]string][]Unplaced) []*demandItem {
	byKey := map[string]*demandItem{}
	var keys []string
	for k, list := range demand {
		for _, u := range list {
			id := strings.Join([]string{k[1], u.Namespace, u.Job, u.Group}, "\x00")
			item := byKey[id]
			if item == nil {
				item = &demandItem{Unplaced: u, pool: k[1]}
				byKey[id] = item
				keys = append(keys, id)
			}
			// Work no datacenter with nodes could take is reported under
			// no datacenter; the patterns of its job say where it may go.
			if k[0] != "" && !slices.Contains(item.dcs, k[0]) {
				item.dcs = append(item.dcs, k[0])
			}
		}
	}
	slices.Sort(keys)
	items := make([]*demandItem, 0, len(keys))
	for _, id := range keys {
		slices.Sort(byKey[id].dcs)
		items = append(items, byKey[id])
	}
	return items
}

// demandRun is one look at the blocked work.
type demandRun struct {
	r      *runner
	now    time.Time
	groups []*demandGroup
	cfg    *NodeScalingConfig

	// unhelped is the work this look found that more nodes will not help,
	// by task group, with the reason (capacity.go).
	unhelped map[targetKey]string

	// comingFor are the groups that this look gave work to, or that have nodes on their way for
	// it, by task group (coming.go).
	comingFor map[targetKey][]*demandGroup

	// poolTotal are the nodes that count against the maximum of each pool.
	poolTotal map[string]int64

	// index is that of the state at the start of the look. empty says which of
	// the nodes this look asked about are without work (nodegroup_nodes.go).
	index uint64
	empty map[string]bool

	// unheard is what unheardNodes returns, once isUnheardRead says that this look asked.
	unheard       func(nodeID string) bool
	isUnheardRead bool

	// mover looks for other places of the work of a node (scaledown_moves.go), nil
	// until a group is about to be lowered.
	mover *mover
}

// poolIsFull reports whether the maximum of the pool of the group leaves no node, with
// those that the packing opened. promised are nodes that count against the maximum and
// are about to be given up.
func (d *demandRun) poolIsFull(g *demandGroup, promised int64) bool {
	most := int64(d.cfg.pool(g.pool).MaxNodes)
	if most <= 0 {
		return false
	}
	total := d.poolTotal[g.pool] - promised
	for _, other := range d.groups {
		if other.pool == g.pool {
			total += other.opened()
		}
	}
	return total >= most
}

// noHelp notes that more nodes will not help the work of a task group.
func (d *demandRun) noHelp(u Unplaced, reason string) {
	d.unhelped[u.key()] = reason
}

// expand picks the group that grows for one allocation of the work.
func (d *demandRun) expand(pool string, candidates []*demandGroup) *demandGroup {
	best := candidates[0]
	var better func(a, b *demandGroup) bool
	switch d.cfg.pool(pool).Expander {
	case ExpanderFill:
		// The fullest group that is below its maximum.
		better = func(a, b *demandGroup) bool {
			return float64(a.projected)/float64(max(a.max, 1)) > float64(b.projected)/float64(max(b.max, 1))
		}
	case ExpanderPriority:
		better = func(a, b *demandGroup) bool { return a.priority < b.priority }
	case ExpanderWeighted:
		better = func(a, b *demandGroup) bool {
			return float64(a.weight)/float64(a.projected+1) > float64(b.weight)/float64(b.projected+1)
		}
	default: // spread
		better = func(a, b *demandGroup) bool { return a.projected < b.projected }
	}
	for _, g := range candidates[1:] {
		if better(g, best) {
			best = g
		}
	}
	return best
}

// scaleForDemand looks at the blocked work once.
func (r *runner) scaleForDemand(ctx context.Context) error {
	now := r.now()
	groups, err := r.readDemandGroups(now)
	if err != nil {
		return err
	}
	degraded := map[string]string{}
	for _, g := range groups {
		if g.degraded != "" {
			degraded[g.name] = g.degraded
		}
	}
	r.degraded.Store(&degraded)
	// Without node groups and without policies nothing uses what the
	// blocked work needs: the blocked evaluations are not even read.
	if len(groups) == 0 && r.policyCount.Load() == 0 {
		r.capacity.replace(map[targetKey]string{})
		return nil
	}
	index, err := r.deps.State().LatestIndex()
	if err != nil {
		return err
	}
	d := &demandRun{r: r, now: now, groups: groups, cfg: r.cfg.NodeScaling, unhelped: map[targetKey]string{}, comingFor: map[targetKey][]*demandGroup{},
		index: index, empty: map[string]bool{}, poolTotal: map[string]int64{}}
	for _, g := range groups {
		d.poolTotal[g.pool] += d.cfg.pool(g.pool).counted(g)
	}
	d.readRaised()
	d.readRaisedTurns()
	d.countJoined()
	d.setReserves()
	blocked := map[string]string{} // reasons to tell, by id
	if err := d.takeStandby(blocked); err != nil {
		return err
	}
	d.lookAtOwn()
	var items []*demandItem
	if r.deps.BlockedDemand != nil {
		items = collectDemandItems(r.deps.BlockedDemand())
	}
	// What this look finds unhelped replaces what the last one found.
	defer func() { r.capacity.replace(d.unhelped) }()

	// Without node groups nothing adds nodes: all the work waits for
	// capacity that is not coming.
	if len(groups) == 0 {
		for _, item := range items {
			d.noHelp(item.Unplaced, "no node group adds nodes")
		}
		return nil
	}

	d.pack(items, blocked)
	d.apply(ctx, blocked)
	d.noteComing()
	d.withdraw()
	d.forgetWork()
	d.scaleDown()
	d.writeKept()
	return nil
}

// neededBy returns how many nodes the blocked work and the minimum of the groups need
// that share the limits of the pool with g.
func (d *demandRun) neededBy(g *demandGroup, groups []*demandGroup) int64 {
	var needed int64
	for _, other := range groups {
		if other.pool == g.pool && other.isDryRun() == g.isDryRun() {
			needed += max(min(max(other.opened(), other.ownMin(other.standby)-other.spec), other.max-other.spec), 0)
		}
	}
	return needed
}

// apply raises the scale of the groups that got work, within the limits of
// the group and of its pool, and tells what could not be done.
func (d *demandRun) apply(ctx context.Context, blocked map[string]string) {
	r := d.r
	// What the dry runs would add does not count against the limits of the pool
	// for the others.
	poolAdded, poolReported := map[string]int64{}, map[string]int64{}
	touched := map[string]bool{}

	for i, g := range d.groups {
		r.settleDecision(g)
		inPool := poolAdded
		if g.isDryRun() {
			inPool = poolReported
		}

		// The work that is blocked: the nodes it needs, less those on their
		// way. What is left of the nodes on their way is free capacity for
		// the headroom.
		need := int64(len(g.nodes))
		blockedAdd := g.opened()
		pendingLeft := g.pendingFree()

		// The headroom, and the reserve for the loss of a datacenter
		// (reserve.go): nodes without work and free capacity ahead of the
		// work. It is an ahead-of-time trigger, so it waits for the cooldown
		// of the group; the blocked work does not.
		var headAdd int64
		var headReason string
		switch {
		case g.hasNode:
			headAdd, headReason = d.aheadShort(g, pendingLeft+g.slow)
		case g.isFirst() && blockedAdd == 0:
			headAdd, headReason = d.aheadShort(g, pendingLeft+g.slow)
			headAdd = min(headAdd, 1)
		}
		switch {
		case headAdd <= 0:
		case g.isStandbyBroken(headAdd):
			headAdd = 0
			blocked["standby/"+g.name] = fmt.Sprintf("the newest nodes of the node group %s are all broken: "+
				"no more nodes are bought for the headroom until one of them is ready", g.name)
		case r.cooling(g):
			headAdd = 0
		}

		// A window of spec.schedule raises the minimum: the group is raised
		// to it, as the blocked work, without waiting for the cooldown.
		minAdd := max(g.ownMin(g.standby)-g.spec, 0)
		total := max(blockedAdd+headAdd, minAdd)
		add := min(total, g.max-g.spec)
		ps := d.cfg.pool(g.pool)
		room := int64(math.MaxInt64)
		if ps.MaxStep > 0 {
			room = min(room, int64(ps.MaxStep)-inPool[g.pool])
		}
		if ps.MaxNodes > 0 {
			room = min(room, int64(ps.MaxNodes)-d.poolTotal[g.pool]-inPool[g.pool])
		}
		if add = min(add, room); headAdd > 0 && room < math.MaxInt64 {
			// What is kept ahead of the work comes after the work of the groups
			// that are still to come.
			add = max(min(add, room-d.neededBy(g, d.groups[i+1:])), min(max(blockedAdd, minAdd), add))
		}
		if add < total {
			blocked["limit/"+g.name] = fmt.Sprintf("%s needs %d more nodes and may add %d (maximum of the group %d, of the pool %d, step %d)",
				g.name, total, max(add, 0), g.max, ps.MaxNodes, ps.MaxStep)
		}
		// The work of the group that the maximum of the group or of the
		// pool leaves without a node is not helped. A step limit only
		// spreads the nodes over more looks.
		withoutStep := min(blockedAdd, g.max-g.spec)
		if ps.MaxNodes > 0 {
			withoutStep = min(withoutStep, int64(ps.MaxNodes)-d.poolTotal[g.pool]-inPool[g.pool])
		}
		if withoutStep < blockedAdd && !g.isDryRun() {
			for _, u := range g.bucket {
				d.noHelp(u, fmt.Sprintf("the node group %s or its pool is at its maximum", g.name))
			}
		}
		if reason := g.waitsFor(); reason != "" {
			blocked["refused/"+g.name] = reason
		}
		if g.isStopped && !g.isDryRun() {
			for _, u := range g.bucket {
				d.noHelp(u, fmt.Sprintf("the node group %s, which would take it, makes no nodes for now: %s", g.name, g.refused))
			}
		}
		if add <= 0 {
			continue
		}
		inPool[g.pool] += add
		touched[g.name] = true
		g.raised = true

		desired := g.spec + add
		if r.lastDemand[g.name] == desired && g.isDryRun() {
			continue
		}
		var reasons []string
		if blockedAdd > 0 {
			reasons = append(reasons, fmt.Sprintf("blocked work needs %d nodes (%d already asked for): %s", need, g.pending, demandJobs(g.bucket)))
		}
		if headAdd > 0 {
			reasons = append(reasons, headReason)
		}
		if minAdd > 0 && minAdd >= blockedAdd+headAdd {
			reasons = append(reasons, fmt.Sprintf("minimum %d (%s)%s", g.min, g.windows, g.besideStandby()))
		}
		check := checkBlockedDemand
		switch {
		case minAdd > 0 && minAdd >= blockedAdd+headAdd:
			check = checkSchedule
		case blockedAdd == 0:
			check = checkHeadroom
		}
		reason := strings.Join(reasons, "; ") + fmt.Sprintf(" [%d ready, spec %d]", g.ready, g.spec)
		held, err := r.scaleGroupUp(g, desired, reason, check)
		if err != nil {
			r.logger.Warn("failed to raise the scale of a node group", "node_group", g.name, "error", err)
			continue
		}
		if held != "" {
			continue
		}
		if !g.isDryRun() {
			d.noteWork(g, add, desired)
		}
		r.recordDecision(g, desired, check, reason)
		r.lastDemand[g.name] = desired
	}
	for name := range r.lastDemand {
		if !touched[name] {
			delete(r.lastDemand, name)
		}
	}

	// Tell what is not done, once per reason.
	seen := map[string]bool{}
	for id, reason := range blocked {
		seen[id] = true
		if r.told[id] == reason {
			continue
		}
		r.told[id] = reason
		typ, ev := d.event(id, reason)
		if r.deps.PublishEvent != nil {
			ev.Time = d.now.UnixNano()
			r.deps.PublishEvent(typ, ev)
		}
	}
	for id := range r.told {
		if !seen[id] {
			delete(r.told, id)
		}
	}
}

// event builds the event that tells a reason why work is not helped.
func (d *demandRun) event(id, reason string) (string, *structs.ScalingDecisionEvent) {
	kind, rest, _ := strings.Cut(id, "/")
	ev := &structs.ScalingDecisionEvent{Direction: "up", Reason: reason}
	typ := structs.TypeScalingNodeBlocked
	switch kind {
	case "unverifiable":
		typ = structs.TypeScalingNodeUnverifiable
		ev.Reason = "a node that does not exist yet cannot be shown to pass " + reason + ", so no node is added for it"
		fillWork(ev, rest)
	case "toolarge":
		typ = structs.TypeScalingNodeAllocationTooLarge
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) == 2 {
			fillWork(ev, parts[1])
		}
	case "nogroup", "stuck":
		fillWork(ev, rest)
	case "atmax":
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) == 2 {
			ev.Group = parts[0]
		}
	case "limit", "refused", "standby", "meta":
		ev.Group = rest
	case "unhealthy":
		ev.Group = rest
		ev.Reason = "the node group " + rest + " is left out of the blocked work: " + reason
	}
	return typ, ev
}

// healthyGroups returns the groups whose nodes are not missing. Whether another group
// takes the work of a refused one is up to withoutRefused, but one that has stopped is no
// reason to leave out those whose nodes are missing.
func healthyGroups(groups []*demandGroup) []*demandGroup {
	healthy := make([]*demandGroup, 0, len(groups))
	hasOther := false
	for _, g := range groups {
		if g.degraded == "" || g.refused != "" {
			healthy = append(healthy, g)
			hasOther = hasOther || !g.isStopped
		}
	}
	if !hasOther {
		return nil
	}
	return healthy
}

// fillWork sets the job of an event from "namespace/job/group".
func fillWork(ev *structs.ScalingDecisionEvent, id string) {
	parts := strings.SplitN(id, "/", 3)
	if len(parts) == 3 {
		ev.Namespace, ev.JobID, ev.Group = parts[0], parts[1], parts[2]
	}
}

// demandJobs lists the jobs of the work of a bucket for the reason of a
// decision.
func demandJobs(bucket []Unplaced) string {
	seen := map[string]bool{}
	var jobs []string
	for _, u := range bucket {
		id := u.Namespace + "/" + u.Job
		if !seen[id] {
			seen[id] = true
			jobs = append(jobs, id)
		}
	}
	slices.Sort(jobs)
	if len(jobs) > 5 {
		jobs = append(jobs[:5], fmt.Sprintf("and %d more", len(jobs)-5))
	}
	return strings.Join(jobs, ", ")
}

// scaleGroupUp raises the scale of a group.
func (r *runner) scaleGroupUp(g *demandGroup, desired int64, reason, check string) (string, error) {
	return r.scaleGroup(g, desired, sdk.ScaleDirectionUp, reason, check)
}

// scaleGroup hands a decision to the executor, which applies the rate limit,
// the oscillation guard and the dry run of the group. It returns the reason
// the executor held the action for, one of the Hold constants, and "" for an
// action that was made: the callers note a scaling only when it was made
// (review finding ASC-6).
func (r *runner) scaleGroup(g *demandGroup, desired int64, dir sdk.ScaleDirection, reason, check string) (string, error) {
	c, t, err := r.groupTarget(g)
	if err != nil {
		return "", err
	}
	action := sdk.ScalingAction{
		Count:     desired,
		Direction: dir,
		Reason:    reason,
	}
	held, err := r.exec.execute(c, t, action, check, r.now())
	if held != "" {
		r.logger.Debug("the scaling of a node group was held", "node_group", g.name, "count", desired, "held", held)
	}
	return held, err
}

// groupTarget returns what the executor needs to scale a node group: its
// policy and the state of the object.
func (r *runner) groupTarget(g *demandGroup) (*compiledPolicy, *targetState, error) {
	key, _ := targetKeyFromPolicy(g.policy)
	object, err := objectTargetFromPolicy(g.policy)
	if err != nil || object == nil {
		return nil, nil, fmt.Errorf("no object target: %v", err)
	}
	t, err := readObjectTarget(r.deps.State(), key, object)
	if err != nil || t == nil {
		return nil, nil, fmt.Errorf("reading the group: %v", err)
	}
	// The look decided on the scale it read at its start: the executor
	// writes only if it is still that one (review finding ASC-7).
	t.desired = g.spec

	sp := parsePolicy(g.policy)
	sp.Target = parseTarget(nil, g.policy.Target)
	sp.Target.Name = "nomad"
	r.proc.canonicalizePolicy(&sp)
	return &compiledPolicy{policy: &sp, key: key, object: object}, t, nil
}

// cooling reports whether the group is in its cooldown or suspended, which
// holds the ahead-of-time triggers.
func (r *runner) cooling(g *demandGroup) bool {
	c, t, err := r.groupTarget(g)
	if err != nil {
		return true
	}
	now := r.now()
	until, _ := r.exec.blockedUntil(c.key, c.policy, t, now)
	return now.Before(until)
}

// demandLoop looks at the blocked work every interval until ctx is canceled.
func (r *runner) demandLoop(ctx context.Context) {
	ticker := time.NewTicker(r.cfg.NodeScaling.interval())
	defer ticker.Stop()
	for {
		// What the looks note is whole at any time, so one that broke off is as one that failed.
		err := panics.Pass(r.logger, "autoscaler_blocked_work", func() error { return r.scaleForDemand(ctx) })
		if err != nil {
			r.logger.Warn("looking at the blocked work failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
