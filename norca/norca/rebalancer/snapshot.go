// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-memdb"
)

// StateReader is the part of the server state a pass reads: that of the
// scheduler checks, the evaluations and the node groups. The state store and
// its snapshots meet it.
type StateReader interface {
	scheduler.PlacementState

	Evals(ws memdb.WatchSet, sort state.SortOption) (memdb.ResultIterator, error)
	EvalsByJob(ws memdb.WatchSet, namespace, jobID string) ([]*structs.Evaluation, error)
	CustomObjects(ws memdb.WatchSet, group, kind, namespace string, sort state.SortOption) (memdb.ResultIterator, error)
}

var (
	_ StateReader = (*state.StateStore)(nil)
	_ StateReader = (*state.StateSnapshot)(nil)
)

// regionDatacenter is the datacenter of a unit with the region scope.
const regionDatacenter = "*"

// The skips of a unit with a fixed text.
const (
	skipNodePools = "node pool not in node_pools"
	skipSpread    = "the pool uses the spread algorithm"
)

// The reasons of a node that is no candidate with a fixed text.
const (
	reasonProtected = "protected"
	reasonSysbatch  = "a sysbatch allocation runs"
)

// The pins the snapshot adds to structs.TaskGroup.RebalancePins.
const (
	pinCSISingle            = "a CSI volume with single-node or single-writer access"
	pinCSIRequestedTopology = "a CSI volume with requested topologies only"
	pinClientUnknown        = "client status unknown"
	pinBlockedVMImage       = "the image of a VM is blocked, so it would not start again"
)

// singleNodeAccessMode is the prefix of the CSI access modes that allow a
// single node only.
const singleNodeAccessMode = "single-node-"

// View is what one pass sees of the region.
type View struct {
	// Units are the units to plan, by pool and datacenter.
	Units []*Unit

	// Skips are the units that are not planned, with the reason, by pool
	// and datacenter. Their NodeID is "".
	Skips []Skip

	// Draining counts the draining nodes of the region, whoever drains
	// them.
	Draining int

	// Measured is the fragmentation of the schedulable nodes of every pool
	// x datacenter that has a node, keyed by {pool, datacenter}. It is
	// measured in both scopes, for skipped units as well.
	Measured map[[2]string]Frag

	// Nodes are all nodes of the state, by ID.
	Nodes []*structs.Node

	// Schedulable are the ready nodes of the region, by ID, those of skipped units
	// too.
	Schedulable []*Node

	// Blocked is the work that waits for room, first the one with the highest
	// priority, then the one that waits longest, then by ID. It is read only
	// with TriggerBlocked, empty otherwise.
	Blocked []*BlockedWork
}

// node returns the node of a unit to plan, nil for none.
func (v *View) node(id string) *Node {
	for _, u := range v.Units {
		for _, n := range u.Nodes {
			if n.ID == id {
				return n
			}
		}
	}
	return nil
}

// BuildView reads the units of the region from s: the schedulable nodes of
// each unit with their non-terminal allocations, why a node is no
// candidate, and why a unit is skipped. The result depends only on s, cfg
// and now: units are sorted by pool and datacenter, nodes and allocations
// by ID. The error is that of ctx when it ends before.
func BuildView(ctx context.Context, s StateReader, cfg *Config, now time.Time) (*View, error) {
	return newViewBuilder(s, cfg, now).build(ctx)
}

// ErrNodeNotFound is the error of a node that is not in the state. The
// error returned wraps it as "node <ID> not found".
var ErrNodeNotFound = errors.New("node not found")

// nodeNotFoundError is ErrNodeNotFound for a node ID.
type nodeNotFoundError struct{ id string }

func (e *nodeNotFoundError) Error() string { return "node " + e.id + " not found" }

func (e *nodeNotFoundError) Unwrap() error { return ErrNodeNotFound }

// NodeView is what a manual move sees of one node and its unit.
type NodeView struct {
	// Unit is the unit of the node by cfg.Scope, with its schedulable
	// nodes; nil when the node is not ready. No skip of the unit applies.
	Unit *Unit

	// Candidate is the node in Unit, nil when the node is not ready. Its
	// NotCandidate is set without the cooldown, which a move skips.
	Candidate *Node

	// Node is the node of the state.
	Node *structs.Node

	// Draining counts the draining nodes of the region, whoever drains
	// them.
	Draining int

	// UnitDraining is the draining node of the unit with the lowest ID, nil
	// for none.
	UnitDraining *structs.Node
}

// BuildNodeView reads the node nodeID and its unit from s, as BuildView
// groups the units: by pool x datacenter, or by pool with the region scope.
// It returns an error wrapping ErrNodeNotFound when the node is not in s.
// Only the nodes of the unit are modeled, and why a node is no candidate is
// computed for the node only.
func BuildNodeView(s StateReader, cfg *Config, now time.Time, nodeID string) (*NodeView, error) {
	b := newViewBuilder(s, cfg, now)
	b.manual = true
	nodes, err := b.readNodes()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(nodes, func(n *structs.Node) bool { return n.ID == nodeID })
	if i < 0 {
		return nil, &nodeNotFoundError{id: nodeID}
	}
	target := nodes[i]

	key := b.unitKey(target)
	g, err := b.group(nodes, &key)
	if err != nil {
		return nil, err
	}
	u := g.units[key]
	nv := &NodeView{Node: target, Draining: g.draining, UnitDraining: firstDraining(u)}
	if !target.Ready() {
		return nv, nil
	}
	j := slices.IndexFunc(u.schedulable, func(n *Node) bool { return n.ID == nodeID })
	candidate := u.schedulable[j]
	if candidate.NotCandidateKind, candidate.NotCandidate, err = b.notCandidate(candidate); err != nil {
		return nil, err
	}
	nv.Unit = &Unit{Pool: u.pool, Datacenter: u.datacenter, Scope: cfg.Scope, Nodes: u.schedulable}
	nv.Candidate = candidate
	return nv, nil
}

// OwnWork returns whether the rebalancer has work left in s with the loop
// off: a node drains under the rebalancer's drain, or, with after_drain =
// "eligible" and dry_run off, a node is to be restored, also one whose client
// is still away. Under dry_run a restore never happens, so a pending restore
// is no work. It reads only the nodes.
func OwnWork(s StateReader, cfg *Config) (bool, error) {
	nodes, err := (&viewBuilder{s: s}).readNodes()
	if err != nil {
		return false, err
	}
	return ownWork(nodes, cfg), nil
}

// ownWork is OwnWork over the nodes of a state.
func ownWork(nodes []*structs.Node, cfg *Config) bool {
	restores := cfg.AfterDrain == AfterDrainEligible && !cfg.DryRun
	for _, n := range nodes {
		if n.DrainStrategy != nil && ownDrain(n) {
			return true
		}
		if restores && n.RebalanceRestores() {
			return true
		}
	}
	return false
}

// newViewBuilder returns the builder of a view of s.
func newViewBuilder(s StateReader, cfg *Config, now time.Time) *viewBuilder {
	return &viewBuilder{
		s:           s,
		cfg:         cfg,
		now:         now,
		jobs:        map[[2]string]*structs.Job{},
		deployments: map[[2]string]*structs.Deployment{},
		volumes:     map[[2]string]*structs.CSIVolume{},
		blocked:     map[[2]string]map[string]string{},
		misses:      map[[3]string]bool{},
		holding:     map[string]*BlockedWork{},
		spread:      map[string]bool{},
	}
}

// viewBuilder builds one view. It reads each job with its deployment and its
// blocked evaluations, each volume and each pool once.
type viewBuilder struct {
	s   StateReader
	cfg *Config
	now time.Time

	// manual is set for the view of a manual move, which skips the
	// cooldown of a node.
	manual bool

	jobs        map[[2]string]*structs.Job
	deployments map[[2]string]*structs.Deployment
	volumes     map[[2]string]*structs.CSIVolume
	blocked     map[[2]string]map[string]string // blockedGroups by job
	misses      map[[3]string]bool              // missesAlloc by job and group
	spread      map[string]bool
	holding     map[string]*BlockedWork // the held works by HeldBy, set by readBlocked

	sched      *structs.SchedulerConfiguration
	schedRead  bool
	nodeGroups []nodeGroup
	groupsRead bool

	blockedImages map[string]bool // the digests that a VMStore blocks, nil before they are read
}

// nodeGroup is a NodeGroup object that covers its pool x datacenter.
type nodeGroup struct{ name, pool, datacenter string }

// unitNodes are the nodes of a unit, or of a pool x datacenter, before the
// skips.
type unitNodes struct {
	pool, datacenter string

	// all are the nodes in any status, by ID.
	all []*structs.Node

	// schedulable are the ready nodes, by ID.
	schedulable []*Node
}

func (b *viewBuilder) build(ctx context.Context) (*View, error) {
	nodes, err := b.readNodes()
	if err != nil {
		return nil, err
	}
	g, err := b.group(nodes, nil)
	if err != nil {
		return nil, err
	}
	v := &View{Nodes: nodes, Schedulable: g.schedulable, Measured: map[[2]string]Frag{}, Draining: g.draining}
	if b.cfg.Trigger == TriggerBlocked {
		if v.Blocked, err = b.readBlocked(nodes); err != nil {
			return nil, err
		}
	}

	for key, pair := range g.pairs {
		v.Measured[key] = Fragmentation(pair.schedulable)
	}

	keys := slices.SortedFunc(maps.Keys(g.units), func(a, b [2]string) int {
		return cmp.Or(strings.Compare(a[0], b[0]), strings.Compare(a[1], b[1]))
	})
	for _, key := range keys {
		u := g.units[key]
		kind, reason, err := b.unitSkip(u)
		if err != nil {
			return nil, err
		}
		if kind != "" {
			v.Skips = append(v.Skips, Skip{NodePool: u.pool, Datacenter: u.datacenter, Kind: kind, Reason: reason})
			continue
		}
		for _, n := range u.schedulable {
			// Each blocked group with an allocation in the region costs a run of
			// the reconciler, up to 9 ms (missesAlloc). With hundreds of them that
			// is seconds, which a leader that steps down must not wait for.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if n.NotCandidateKind, n.NotCandidate, err = b.notCandidate(n); err != nil {
				return nil, err
			}
		}
		v.Units = append(v.Units, &Unit{Pool: u.pool, Datacenter: u.datacenter, Scope: b.cfg.Scope, Nodes: u.schedulable})
	}
	return v, nil
}

// grouping is the nodes of a state grouped by pool x datacenter (pairs) and
// by unit, with their ready nodes by ID and the count of the draining nodes of the
// region.
type grouping struct {
	pairs, units map[[2]string]*unitNodes
	schedulable  []*Node
	draining     int
}

// unitKey returns the key of the unit of n: {pool, datacenter}, or
// {pool, "*"} with the region scope.
func (b *viewBuilder) unitKey(n *structs.Node) [2]string {
	key := [2]string{n.NodePool, n.Datacenter}
	if b.cfg.Scope == ScopeRegion {
		key[1] = regionDatacenter
	}
	return key
}

// group groups nodes, sorted by ID, by pool x datacenter and by unit, and
// models their ready nodes. With only set, it groups the nodes of that unit
// only; the draining nodes of the whole region are counted either way.
func (b *viewBuilder) group(nodes []*structs.Node, only *[2]string) (*grouping, error) {
	g := &grouping{pairs: map[[2]string]*unitNodes{}, units: map[[2]string]*unitNodes{}}
	get := func(m map[[2]string]*unitNodes, key [2]string) *unitNodes {
		if m[key] == nil {
			m[key] = &unitNodes{pool: key[0], datacenter: key[1]}
		}
		return m[key]
	}
	for _, n := range nodes {
		if n.DrainStrategy != nil {
			g.draining++
		}
		unitKey := b.unitKey(n)
		if only != nil && unitKey != *only {
			continue
		}
		pair, unit := get(g.pairs, [2]string{n.NodePool, n.Datacenter}), get(g.units, unitKey)
		pair.all = append(pair.all, n)
		unit.all = append(unit.all, n)
		if !n.Ready() {
			continue
		}
		mn, err := b.node(n)
		if err != nil {
			return nil, err
		}
		pair.schedulable = append(pair.schedulable, mn)
		unit.schedulable = append(unit.schedulable, mn)
		g.schedulable = append(g.schedulable, mn)
	}
	return g, nil
}

// firstDraining returns the first draining node of u by ID, nil for none.
func firstDraining(u *unitNodes) *structs.Node {
	for _, n := range u.all {
		if n.DrainStrategy != nil {
			return n
		}
	}
	return nil
}

// unitDrainingReason is the text of a unit with a draining node, the skip of
// a pass and the refusal of a move.
func unitDrainingReason(n *structs.Node) string {
	return fmt.Sprintf("node %s of the unit is draining", n.Name)
}

// readNodes returns every node of the state, by ID.
func (b *viewBuilder) readNodes() ([]*structs.Node, error) {
	iter, err := b.s.Nodes(nil)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading the nodes: %w", err)
	}
	var nodes []*structs.Node
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		nodes = append(nodes, raw.(*structs.Node))
	}
	slices.SortFunc(nodes, func(a, b *structs.Node) int { return strings.Compare(a.ID, b.ID) })
	return nodes, nil
}

// node builds the model of a schedulable node: its capacity, and its
// non-terminal allocations by ID, whose sum is Used.
func (b *viewBuilder) node(n *structs.Node) (*Node, error) {
	allocs, err := b.s.AllocsByNode(nil, n.ID)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading the allocations of node %s: %w", n.ID, err)
	}
	slices.SortFunc(allocs, func(a, b *structs.Allocation) int { return strings.Compare(a.ID, b.ID) })

	mn := &Node{
		ID:         n.ID,
		Name:       n.Name,
		Datacenter: n.Datacenter,
		Pool:       n.NodePool,
		Capacity:   nodeCapacity(n),
		Raw:        n,
	}
	for _, a := range allocs {
		if a.TerminalStatus() {
			continue
		}
		ma, err := b.alloc(a)
		if err != nil {
			return nil, err
		}
		mn.Allocs = append(mn.Allocs, ma)
		mn.Used.CPU += ma.Resources.CPU
		mn.Used.MemoryMB += ma.Resources.MemoryMB
	}
	return mn, nil
}

// alloc builds the model of an allocation. Its datacenters are those of
// the current version of the job, because the scheduler places the
// replacement with it; those of the version it runs only when the job is
// gone.
func (b *viewBuilder) alloc(a *structs.Allocation) (*Alloc, error) {
	current, err := b.job(a.Namespace, a.JobID)
	if err != nil {
		return nil, err
	}
	var datacenters []string
	switch {
	case current != nil:
		datacenters = current.Datacenters
	case a.Job != nil:
		datacenters = a.Job.Datacenters
	}
	return &Alloc{
		ID:          a.ID,
		Namespace:   a.Namespace,
		JobID:       a.JobID,
		Group:       a.TaskGroup,
		Resources:   allocResources(a),
		Stays:       a.Job != nil && a.Job.Type == structs.JobTypeSystem,
		Narrow:      a.RebalanceNarrowed(current),
		Datacenters: datacenters,
		Current:     current,
		Raw:         a,
	}, nil
}

// nodeCapacity returns the resources of n minus its reserved resources.
func nodeCapacity(n *structs.Node) Resources {
	if n.NodeResources == nil && n.Resources == nil {
		return Resources{}
	}
	total := n.ComparableResources()
	r := Resources{CPU: total.Flattened.Cpu.CpuShares, MemoryMB: total.Flattened.Memory.MemoryMB}
	if reserved := n.ComparableReservedResources(); reserved != nil {
		r.CPU -= reserved.Flattened.Cpu.CpuShares
		r.MemoryMB -= reserved.Flattened.Memory.MemoryMB
	}
	return r
}

// allocResources returns the CPU and memory a uses.
func allocResources(a *structs.Allocation) Resources {
	if a.AllocatedResources == nil && a.Resources == nil && a.TaskResources == nil {
		return Resources{}
	}
	c := a.ComparableResources()
	return Resources{CPU: c.Flattened.Cpu.CpuShares, MemoryMB: c.Flattened.Memory.MemoryMB}
}

// unitSkip returns the kind and the text of why u is not planned, an empty
// kind when it is. The first reason that applies wins.
func (b *viewBuilder) unitSkip(u *unitNodes) (SkipKind, string, error) {
	if len(b.cfg.NodePools) > 0 && !slices.Contains(b.cfg.NodePools, u.pool) {
		return KindNodePools, skipNodePools, nil
	}
	if len(u.schedulable) < b.cfg.MinPoolNodes {
		return KindMinPoolNodes, fmt.Sprintf("%d schedulable nodes, fewer than min_pool_nodes %d", len(u.schedulable), b.cfg.MinPoolNodes), nil
	}
	spread, err := b.usesSpread(u.pool)
	if err != nil {
		return "", "", err
	}
	if spread {
		return KindSpread, skipSpread, nil
	}
	name, err := b.coveringNodeGroup(u.pool, u.datacenter)
	if err != nil {
		return "", "", err
	}
	if name != "" {
		return KindNodeGroup, "covered by node group " + name, nil
	}
	if n := firstDraining(u); n != nil {
		return KindUnitDraining, unitDrainingReason(n), nil
	}
	return "", "", nil
}

// usesSpread returns whether the effective scheduler algorithm of the pool
// is spread.
func (b *viewBuilder) usesSpread(pool string) (bool, error) {
	if spread, ok := b.spread[pool]; ok {
		return spread, nil
	}
	if !b.schedRead {
		_, sched, err := b.s.SchedulerConfig()
		if err != nil {
			return false, fmt.Errorf("rebalancer: reading the scheduler configuration: %w", err)
		}
		if sched == nil {
			// WithNodePool needs a configuration to apply the pool to.
			sched = &structs.SchedulerConfiguration{}
		}
		b.sched, b.schedRead = sched, true
	}
	np, err := b.s.NodePoolByName(nil, pool)
	if err != nil {
		return false, fmt.Errorf("rebalancer: reading node pool %s: %w", pool, err)
	}
	spread := b.sched.WithNodePool(np).EffectiveSchedulerAlgorithm() == structs.SchedulerAlgorithmSpread
	b.spread[pool] = spread
	return spread, nil
}

// coveringNodeGroup returns the name of the first NodeGroup, by name, that
// covers the unit, "" when none does. A NodeGroup covers its pool x
// datacenter unless it is being deleted or spec.enabled is false. With the
// region scope a NodeGroup of the pool covers the unit, whatever its
// datacenter.
func (b *viewBuilder) coveringNodeGroup(pool, datacenter string) (string, error) {
	if !b.groupsRead {
		groups, err := b.readNodeGroups()
		if err != nil {
			return "", err
		}
		b.nodeGroups, b.groupsRead = groups, true
	}
	for _, g := range b.nodeGroups {
		if g.pool == pool && (b.cfg.Scope == ScopeRegion || g.datacenter == datacenter) {
			return g.name, nil
		}
	}
	return "", nil
}

// readNodeGroups returns the NodeGroup objects that cover their pool x
// datacenter, by name. It reads spec.pool and spec.datacenter as the node
// scaler does.
func (b *viewBuilder) readNodeGroups() ([]nodeGroup, error) {
	iter, err := b.s.CustomObjects(nil, structs.NodeScalingGroup, structs.NodeGroupKind,
		structs.AllNamespacesSentinel, state.SortDefault)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading the node groups: %w", err)
	}
	var groups []nodeGroup
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		obj := raw.(*structs.CustomObject)
		if obj.Deleting() {
			continue
		}
		if enabled, ok := obj.Spec["enabled"].(bool); ok && !enabled {
			continue
		}
		pool, _ := obj.Spec["pool"].(string)
		datacenter, _ := obj.Spec["datacenter"].(string)
		groups = append(groups, nodeGroup{name: obj.Name, pool: pool, datacenter: datacenter})
	}
	slices.SortFunc(groups, func(a, b nodeGroup) int { return strings.Compare(a.name, b.name) })
	return groups, nil
}

// notCandidate returns the kind and the text of why n may not be drained,
// an empty kind for a candidate. The checks run in a fixed order and the first
// that applies wins; each check visits all allocations of n by ID before the next
// starts. The allocations that stay on the node, those of system jobs (their CSI
// plugins included), give no reason. A CSI plugin of any other job moves and needs
// the opt-in.
//
// A blocked group keeps the node out (blockedGroup). The other groups of the job
// are placed as always.
func (b *viewBuilder) notCandidate(n *Node) (SkipKind, string, error) {
	if n.Raw.Meta[structs.NodeMetaRebalanceProtect] == "true" {
		return KindProtected, reasonProtected, nil
	}
	if !b.manual {
		until, cooldown := b.cooldownUntil(n.Raw)
		// Another drain of the node would end the hold (holdWork).
		if w := b.holding[n.ID]; w != nil && !(cooldown && !until.Before(w.HeldUntil)) {
			return KindCooldown, fmt.Sprintf("drained for %s, which still waits: not drained again until %s", w.Key(), w.HeldUntil.Format(time.RFC3339)), nil
		}
		if cooldown {
			return KindCooldown, "in cooldown until " + until.UTC().Format(time.RFC3339), nil
		}
	}

	moving := n.moving()
	for _, a := range moving {
		d, err := b.deployment(a.Namespace, a.JobID)
		if err != nil {
			return "", "", err
		}
		if d != nil && d.Active() {
			return KindDeployment, fmt.Sprintf("job %s/%s has an active deployment", a.Namespace, a.JobID), nil
		}
	}
	for _, a := range moving {
		blocked, err := b.blockedGroup(a.Namespace, a.JobID, a.Group)
		if err != nil {
			return "", "", err
		}
		if blocked != "" {
			return KindBlockedGroup, fmt.Sprintf("group %s/%s/%s is blocked: its replacement would not be tried", a.Namespace, a.JobID, a.Group), nil
		}
	}
	for _, a := range moving {
		if a.Raw.Job != nil && a.Raw.Job.Type == structs.JobTypeSysBatch {
			return KindSysbatch, reasonSysbatch, nil
		}
	}
	for _, a := range moving {
		pin, err := b.pin(a)
		if err != nil {
			return "", "", err
		}
		if pin != "" {
			return KindPinned, fmt.Sprintf("allocation %s of %s/%s group %s is pinned: %s", a.ID, a.Namespace, a.JobID, a.Group, pin), nil
		}
	}
	for _, a := range moving {
		current, err := b.job(a.Namespace, a.JobID)
		if err != nil {
			return "", "", err
		}
		if !a.Raw.AllowsRebalance() || !current.AllowsRebalance(a.Group) {
			return KindNotOptedIn, fmt.Sprintf("allocation %s of %s/%s group %s does not allow rebalancing", a.ID, a.Namespace, a.JobID, a.Group), nil
		}
	}
	return "", "", nil
}

// cooldownUntil returns the end of the cooldown of n after its last drain
// that counts (cooldownEnd), and whether the cooldown still runs.
func (b *viewBuilder) cooldownUntil(n *structs.Node) (time.Time, bool) {
	until, counts := cooldownEnd(n, b.cfg.NodeCooldown)
	return until, counts && b.now.Before(until)
}

// pin returns the first thing that ties a to its node, "" for none: the
// pins of its group in the version it runs, then in the current version,
// then a client status of unknown. Within a version: RebalancePins, then
// CSI volumes by volume name, then a blocked image of a VM.
//
// Only what the simulation cannot check is a pin: that data, or knowledge
// about data, is on the node, or that no node starts the replacement. Ports, devices, constraints and the separate
// and colocate rules are checked on each target.
func (b *viewBuilder) pin(a *Alloc) (string, error) {
	current, err := b.job(a.Namespace, a.JobID)
	if err != nil {
		return "", err
	}
	for _, job := range []*structs.Job{a.Raw.Job, current} {
		if job == nil {
			continue
		}
		tg := job.LookupTaskGroup(a.Group)
		if tg == nil {
			continue
		}
		if pins := tg.RebalancePins(); len(pins) > 0 {
			return pins[0], nil
		}
		pin, err := b.csiPin(a, tg)
		if err != nil {
			return "", err
		}
		if pin != "" {
			return pin, nil
		}
		blocked, err := b.blockedVMImages()
		if err != nil {
			return "", err
		}
		if tg.HasVMImage(blocked) {
			return pinBlockedVMImage, nil
		}
	}
	if a.Raw.ClientStatus == structs.AllocClientStatusUnknown {
		return pinClientUnknown, nil
	}
	return "", nil
}

// blockedVMImages returns the digests of the images that no VM may start from.
func (b *viewBuilder) blockedVMImages() (map[string]bool, error) {
	if b.blockedImages != nil {
		return b.blockedImages, nil
	}
	iter, err := b.s.CustomObjects(nil, structs.VMGroup, structs.VMStoreKind, structs.AllNamespacesSentinel, state.SortDefault)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading the blocked images: %w", err)
	}
	b.blockedImages = map[string]bool{}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		for _, digest := range structs.BlockedVMImages(raw.(*structs.CustomObject)) {
			b.blockedImages[digest] = true
		}
	}
	return b.blockedImages, nil
}

// csiPin returns the pin of the CSI volumes of tg:
//
//   - a claim that is freed only after the allocation stopped, so that the
//     replacement would wait for it: any with a single-node access mode, and
//     the only write claim of a multi-node-single-writer volume, when a holds
//     it (structs.CSIVolume.HasFreeWriteClaims). A reader of such a volume
//     moves freely;
//   - a volume whose topologies were requested but not returned by the storage
//     provider, as the scheduler checks only the returned ones.
func (b *viewBuilder) csiPin(a *Alloc, tg *structs.TaskGroup) (string, error) {
	for _, name := range slices.Sorted(maps.Keys(tg.Volumes)) {
		req := tg.Volumes[name]
		if req == nil || req.Type != structs.VolumeTypeCSI {
			continue
		}
		if strings.HasPrefix(string(req.AccessMode), singleNodeAccessMode) {
			return pinCSISingle, nil
		}
		vol, err := b.csiVolume(a.Raw, req)
		if err != nil {
			return "", err
		}
		if vol == nil {
			continue
		}
		if _, writes := vol.WriteClaims[a.ID]; writes && vol.AccessMode == structs.CSIVolumeAccessModeMultiNodeSingleWriter {
			return pinCSISingle, nil
		}
		if requestedTopologyOnly(vol) {
			return pinCSIRequestedTopology, nil
		}
	}
	return "", nil
}

// requestedTopologyOnly returns whether topologies of vol were requested but not
// returned by the storage provider: the scheduler checks only the returned ones.
func requestedTopologyOnly(vol *structs.CSIVolume) bool {
	return len(vol.Topologies) == 0 && vol.RequestedTopologies != nil &&
		len(vol.RequestedTopologies.Required)+len(vol.RequestedTopologies.Preferred) > 0
}

// csiVolume returns the CSI volume that req names for a, nil when it does not
// exist or req asks for no CSI volume.
func (b *viewBuilder) csiVolume(a *structs.Allocation, req *structs.VolumeRequest) (*structs.CSIVolume, error) {
	if req == nil || req.Type != structs.VolumeTypeCSI {
		return nil, nil
	}
	source := req.Source
	if req.PerAlloc {
		source += structs.AllocSuffix(a.Name)
	}
	return b.volume(a.Namespace, source)
}

// job returns the current version of the job, nil when it is gone.
func (b *viewBuilder) job(namespace, id string) (*structs.Job, error) {
	key := [2]string{namespace, id}
	if j, ok := b.jobs[key]; ok {
		return j, nil
	}
	j, err := b.s.JobByID(nil, namespace, id)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading job %s/%s: %w", namespace, id, err)
	}
	b.jobs[key] = j
	return j, nil
}

// deployment returns the latest deployment of the job, nil for none.
func (b *viewBuilder) deployment(namespace, jobID string) (*structs.Deployment, error) {
	key := [2]string{namespace, jobID}
	if d, ok := b.deployments[key]; ok {
		return d, nil
	}
	d, err := b.s.LatestDeploymentByJobID(nil, namespace, jobID)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading the deployment of job %s/%s: %w", namespace, jobID, err)
	}
	b.deployments[key] = d
	return d, nil
}

// blockedGroups is the function blockedGroups for the job.
func (b *viewBuilder) blockedGroups(namespace, jobID string) (map[string]string, error) {
	key := [2]string{namespace, jobID}
	if groups, ok := b.blocked[key]; ok {
		return groups, nil
	}
	groups, err := blockedGroups(b.s, namespace, jobID)
	if err != nil {
		return nil, err
	}
	b.blocked[key] = groups
	return groups, nil
}

// blockedGroup returns the ID of the newest evaluation that is blocked for the
// group, "" when the group is not blocked. An allocation of a blocked group must
// stay where it is: the scheduler gives up on a group at its first failure, so it
// would stop the allocation and not try its replacement, wherever that one fits.
// In a group with per_alloc volumes it tries those of the other volumes, unless the
// nodes lack room. The evaluation keeps only the first failure and does not tell
// which it was, so an allocation of such a group stays too.
//
// A group is blocked while it misses an allocation too: one that has all of them
// was placed since the evaluation was created. When that is not known, the group
// counts as blocked.
func (b *viewBuilder) blockedGroup(namespace, jobID, group string) (string, error) {
	groups, err := b.blockedGroups(namespace, jobID)
	if err != nil {
		return "", err
	}
	id := groups[group]
	if id == "" {
		return "", nil
	}
	key := [3]string{namespace, jobID, group}
	misses, ok := b.misses[key]
	if !ok {
		if misses, err = b.missesAlloc(namespace, jobID, group); err != nil {
			return "", err
		}
		b.misses[key] = misses
	}
	if !misses {
		return "", nil
	}
	return id, nil
}

// missesAlloc returns whether the scheduler has an allocation of the group to
// place, or may have: before it places the current version of the job, and for a
// job that is gone or not a service or batch job, that is not known. It runs the
// reconciler over all allocations of the job, about 0.1 ms for a small job and 9
// ms for 1000 allocations of an older version. Nothing that is cheaper tells it
// for sure: a failed allocation without a retry left, for one, is missing in the
// count of the group, and the scheduler does not replace it.
func (b *viewBuilder) missesAlloc(namespace, jobID, group string) (bool, error) {
	job, err := b.job(namespace, jobID)
	if err != nil {
		return false, err
	}
	if job == nil || job.Type != structs.JobTypeService && job.Type != structs.JobTypeBatch {
		return true, nil
	}
	_, err = scheduler.NewPlacementSim(hclog.NewNullLogger(), b.s).Group(namespace, jobID, group)
	switch {
	case err == nil, errors.Is(err, scheduler.ErrNotCurrentVersion):
		return true, nil
	case errors.Is(err, scheduler.ErrNoPlacement):
		return false, nil
	default:
		return false, fmt.Errorf("rebalancer: simulating the group %s of job %s/%s: %w", group, namespace, jobID, err)
	}
}

// volume returns the CSI volume, nil when it does not exist.
func (b *viewBuilder) volume(namespace, id string) (*structs.CSIVolume, error) {
	key := [2]string{namespace, id}
	if v, ok := b.volumes[key]; ok {
		return v, nil
	}
	v, err := b.s.CSIVolumeByID(nil, namespace, id)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading CSI volume %s/%s: %w", namespace, id, err)
	}
	b.volumes[key] = v
	return v, nil
}
