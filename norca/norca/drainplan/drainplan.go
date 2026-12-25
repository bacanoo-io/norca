// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package drainplan says which work of a node would find no other place when the node
// is drained. The autoscaler asks it before it lowers a node group, and the servers
// answer Node.DrainPlan with it, so that both follow one rule.
//
// The scheduler is asked for a place for each allocation, one after the other, on the
// other nodes of the region (scheduler.PlacementSim). A place that only preemption would
// make does not count. A drain stops the allocations also without a place, so this is
// the only way to know before.
//
// The work that is still on other nodes that go gets its places first: nodes that drain
// together would be promised the same ones otherwise.
//
// Work that failed and waits for its reschedule delay may come back to its node, so it holds
// the node when it has no other place. It does not when the node cannot take it any more
// either: then nothing is lost with the node (isRefusedAtHome).
package drainplan

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/hashicorp/go-hclog"
)

// Unheard is the kind of an allocation that only nodes would take of which the leader has not
// heard since it took over (Limits.Unheard). Whether it has a place is not known yet.
const Unheard = "unheard"

// deadlineNodes is after how many nodes the time is looked at.
const deadlineNodes = 128

// roomReasons are the reasons of the scheduler for a node without the room. Other reasons,
// a distinct_property say, can end when an allocation moves away.
var roomReasons = []string{"cpu", "memory", "disk"}

// Planner looks for the places on one snapshot of the state.
type Planner struct {
	logger hclog.Logger
	snap   *state.StateSnapshot

	// Once the nodes of the region were read:
	nodes []*structs.Node       // the ready ones
	going []*structs.Allocation // what still runs on the ones that go, the largest first
}

// New returns a planner on the snapshot.
func New(logger hclog.Logger, snap *state.StateSnapshot) *Planner {
	return &Planner{logger: logger, snap: snap}
}

// Stuck is an allocation without another place.
type Stuck struct {
	Alloc *structs.Allocation
	// Kind is one of the structs.DrainPlan constants, or Unheard.
	Kind string
	// Reason is what most of the nodes that could take the job refuse it for, and
	// Nodes how many do. They are empty when there is no such node.
	Reason string
	Nodes  int
}

// IsRoom reports whether the nodes have too little CPU, memory or disk. Every other
// reason can be a text of the job, such as a constraint with the name of a node.
func (s Stuck) IsRoom() bool { return slices.Contains(roomReasons, s.Reason) }

// Limits bound a check. The zero value has none.
type Limits struct {
	// Stuck ends the check after so many allocations without a place.
	Stuck int
	// Deadline ends the check at that time.
	Deadline time.Time
	// Keep are the nodes, by ID, that are no place for the work: they are to stay free.
	Keep map[string]bool
	// Unheard reports whether nobody can say yet that the node is still there, though it looks
	// ready: the leader is new, and has not heard of it. It is no place. nil for none.
	Unheard func(nodeID string) bool
}

func (l Limits) isOver() bool { return !l.Deadline.IsZero() && !time.Now().Before(l.Deadline) }

// Allocs returns the allocations that a drain of the node has to find a place for:
// those that run, and those that failed and wait for their reschedule delay, as they may
// come back to the node. Those of system and sysbatch jobs are left out.
func (p *Planner) Allocs(nodeID string) ([]*structs.Allocation, error) {
	allocs, err := p.snap.AllocsByNode(nil, nodeID)
	if err != nil {
		return nil, err
	}
	var out []*structs.Allocation
	for _, alloc := range allocs {
		if runsOnEveryNode(alloc) {
			continue
		}
		waits, err := p.waits(alloc)
		if err != nil {
			return nil, err
		}
		if waits || !alloc.TerminalStatus() {
			out = append(out, alloc)
		}
	}
	return out, nil
}

// waits reports whether the allocation failed and is placed again after its reschedule
// delay.
func (p *Planner) waits(alloc *structs.Allocation) (bool, error) {
	if alloc.ClientStatus != structs.AllocClientStatusFailed || alloc.ServerTerminalStatus() ||
		alloc.NextAllocation != "" || alloc.FollowupEvalID == "" {
		return false, nil
	}
	eval, err := p.snap.EvalByID(nil, alloc.FollowupEvalID)
	return eval != nil && eval.Status == structs.EvalStatusPending, err
}

// isGoing reports a node that drains, or that the node scaling operator drains as soon
// as it left the load balancers. A node that a person took out of service keeps its work.
func isGoing(node *structs.Node) bool {
	return node.DrainStrategy != nil ||
		node.SchedulingEligibility == structs.NodeSchedulingIneligible && node.Meta[structs.NodeMetaLeaving] == "true"
}

func runsOnEveryNode(alloc *structs.Allocation) bool {
	return alloc.Job != nil && (alloc.Job.Type == structs.JobTypeSystem || alloc.Job.Type == structs.JobTypeSysBatch)
}

// Check returns those of the allocations of the node that have no other place, and how
// many were not looked at because a limit was reached.
func (p *Planner) Check(nodeID string, allocs []*structs.Allocation, limits Limits) ([]Stuck, int, error) {
	if len(allocs) == 0 {
		return nil, 0, nil
	}
	if err := p.readNodes(); err != nil {
		return nil, 0, err
	}
	sim := scheduler.NewPlacementSim(p.logger, p.snap)

	// The largest first, as in the packing: the small ones fit in what is left.
	allocs = slices.Clone(allocs)
	sortBySize(allocs)
	found := searches{refused: map[groupKey]Stuck{}, full: map[groupKey]map[int]string{}}
	for _, alloc := range p.going {
		if alloc.NodeID == nodeID {
			continue
		}
		// One without a place takes none away, and holds its own node only.
		_, isOver, err := p.place(sim, nodeID, alloc, found, limits)
		if err != nil {
			return nil, 0, err
		}
		if isOver {
			return nil, len(allocs), nil
		}
	}
	var stuck []Stuck
	for i, alloc := range allocs {
		if limits.Stuck > 0 && len(stuck) == limits.Stuck {
			return stuck, len(allocs) - i, nil
		}
		s, isOver, err := p.place(sim, nodeID, alloc, found, limits)
		if err != nil {
			return nil, 0, err
		}
		if isOver {
			return stuck, len(allocs) - i, nil
		}
		if s == nil {
			continue
		}
		isRefused, err := p.isRefusedAtHome(alloc)
		if err != nil {
			return nil, 0, err
		}
		if !isRefused {
			stuck = append(stuck, *s)
		}
	}
	return stuck, 0, nil
}

// isRefusedAtHome reports whether the allocation waits for its reschedule delay, and its own
// node would refuse it for good: the node is not one of the job, does not meet a constraint, or
// has too little CPU, memory or disk beside its system jobs. The other work on the node does
// not count, as it can go. Any other reason may end by itself, a volume in use or an unhealthy
// driver say, and is none.
func (p *Planner) isRefusedAtHome(alloc *structs.Allocation) (bool, error) {
	if waits, err := p.waits(alloc); err != nil || !waits {
		return false, err
	}
	node, err := p.snap.NodeByID(nil, alloc.NodeID)
	if err != nil || node == nil || node.Status != structs.NodeStatusReady {
		return false, err
	}
	// It is asked as if nobody had taken it out of service yet.
	node = node.Copy()
	node.DrainStrategy, node.SchedulingEligibility = nil, structs.NodeSchedulingEligible

	others, err := p.snap.AllocsByNode(nil, node.ID)
	if err != nil {
		return false, err
	}
	others = slices.DeleteFunc(slices.Clone(others), func(other *structs.Allocation) bool {
		return other.ID == alloc.ID || runsOnEveryNode(other)
	})
	sim := scheduler.NewPlacementSim(p.logger, p.snap)
	sim.Vacate(others...)
	check, err := sim.Drained(alloc)
	switch {
	case errors.Is(err, scheduler.ErrNoPlacement), errors.Is(err, scheduler.ErrNotCurrentVersion):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("checking allocation %s on its node: %w", alloc.ID, err)
	case !check.Available(node):
		return true, nil
	}
	place := check.On(node)
	if place.Feasible {
		return false, nil
	}
	if slices.Contains(roomReasons, place.Reason) {
		return true, nil
	}
	job, err := p.snap.JobByID(nil, alloc.Namespace, alloc.JobID)
	return isConstraintOf(alloc.Job, alloc.TaskGroup, place.Reason) || isConstraintOf(job, alloc.TaskGroup, place.Reason), err
}

// isConstraintOf reports whether the reason is a constraint of the group that only the node
// itself can meet or not. Those on distinct values depend on where the other allocations run.
func isConstraintOf(job *structs.Job, group, reason string) bool {
	if job == nil {
		return false
	}
	constraints := slices.Clone(job.Constraints)
	if tg := job.LookupTaskGroup(group); tg != nil {
		constraints = append(constraints, tg.Constraints...)
		for _, task := range tg.Tasks {
			constraints = append(constraints, task.Constraints...)
		}
	}
	return slices.ContainsFunc(constraints, func(c *structs.Constraint) bool {
		return c.Operand != structs.ConstraintDistinctHosts && c.Operand != structs.ConstraintDistinctProperty && c.String() == reason
	})
}

// searches is what the searches for a place in one simulation found out. It only fills
// the nodes, so the next allocation of a group need not try again what failed.
type searches struct {
	refused map[groupKey]Stuck          // the groups that no node takes
	full    map[groupKey]map[int]string // by group, the nodes without the room, with the reason
}

// place moves the allocation to another node than nodeID in the simulation, or returns
// why it has no place. It reports whether the time was over before that was known.
func (p *Planner) place(sim *scheduler.PlacementSim, nodeID string, alloc *structs.Allocation, found searches,
	limits Limits) (*Stuck, bool, error) {

	if limits.isOver() {
		return nil, true, nil
	}
	key, isAlike := keyOf(alloc)
	if s, ok := found.refused[key]; ok && isAlike {
		s.Alloc = alloc
		return &s, false, nil
	}
	check, err := sim.Drained(alloc)
	switch {
	case errors.Is(err, scheduler.ErrNoPlacement):
		return nil, false, nil
	case errors.Is(err, scheduler.ErrNotCurrentVersion):
		return &Stuck{Alloc: alloc, Kind: structs.DrainPlanVersionHeld}, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("checking allocation %s: %w", alloc.ID, err)
	}
	kind := structs.DrainPlanNoPlace
	refusals := map[string]int{}
	full := found.full[key]
	if full == nil && isAlike {
		full = map[int]string{}
		found.full[key] = full
	}
	for n, node := range p.nodes {
		if reason, ok := full[n]; ok && isAlike {
			refusals[reason]++
			continue
		}
		if n%deadlineNodes == deadlineNodes-1 && limits.isOver() {
			return nil, true, nil
		}
		if node.ID == nodeID || limits.Keep[node.ID] || !check.Available(node) {
			continue
		}
		place := check.On(node)
		if place.Feasible && limits.Unheard != nil && limits.Unheard(node.ID) {
			kind = Unheard
			continue
		}
		if place.Feasible {
			sim.Place(check, place)
			return nil, false, nil
		}
		refusals[place.Reason]++
		if isAlike && slices.Contains(roomReasons, place.Reason) {
			full[n] = place.Reason
		}
	}
	s := Stuck{Alloc: alloc, Kind: kind}
	s.Reason, s.Nodes = mostOf(refusals)
	if isAlike {
		found.refused[key] = s
	}
	return &s, false, nil
}

// groupKey is what the place of an allocation depends on: when one finds none, the next
// one of the same key finds none either, as the simulation only fills the nodes.
type groupKey struct {
	namespace, job, group string
	version               uint64
}

// keyOf returns the key of the allocation, and false for one whose place depends on
// more: a volume of its own, or the hint of a move.
func keyOf(alloc *structs.Allocation) (groupKey, bool) {
	if alloc.Job == nil || alloc.DesiredTransition.MigrateNode != nil || alloc.DesiredTransition.MigrateDatacenter != nil ||
		alloc.DeploymentStatus.IsCanary() {
		return groupKey{}, false
	}
	key := groupKey{alloc.Namespace, alloc.JobID, alloc.TaskGroup, alloc.Job.Version}
	tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil {
		return key, false
	}
	for _, volume := range tg.Volumes {
		if volume.PerAlloc {
			return key, false
		}
	}
	return key, true
}

// mostOf returns the reason that most nodes have, the first by name among equals.
func mostOf(refusals map[string]int) (string, int) {
	most := ""
	for reason, n := range refusals {
		if most == "" || n > refusals[most] || n == refusals[most] && reason < most {
			most = reason
		}
	}
	return most, refusals[most]
}

// readNodes reads the ready nodes, those with the most free CPU and memory first: that
// finds a place soon. And the work of the nodes that go.
func (p *Planner) readNodes() error {
	if p.nodes != nil {
		return nil
	}
	iter, err := p.snap.Nodes(nil)
	if err != nil {
		return err
	}
	var going []*structs.Allocation
	type roomy struct {
		node *structs.Node
		free float64
	}
	var list []roomy
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		node := raw.(*structs.Node)
		if isGoing(node) {
			allocs, err := p.Allocs(node.ID)
			if err != nil {
				return err
			}
			going = append(going, allocs...)
		}
		if !node.Ready() || node.NodeResources == nil {
			continue
		}
		allocs, err := p.snap.AllocsByNode(nil, node.ID)
		if err != nil {
			return err
		}
		cpu, memory := float64(node.NodeResources.Cpu.CpuShares), float64(node.NodeResources.Memory.MemoryMB)
		free := 1.0
		if cpu > 0 && memory > 0 {
			usedCPU, usedMemory := 0.0, 0.0
			for _, alloc := range allocs {
				if alloc.ClientTerminalStatus() || alloc.AllocatedResources == nil {
					continue
				}
				used := alloc.AllocatedResources.Comparable()
				usedCPU += float64(used.Flattened.Cpu.CpuShares)
				usedMemory += float64(used.Flattened.Memory.MemoryMB)
			}
			free = min((cpu-usedCPU)/cpu, (memory-usedMemory)/memory)
		}
		list = append(list, roomy{node, free})
	}
	slices.SortFunc(list, func(a, b roomy) int {
		return cmp.Or(cmp.Compare(b.free, a.free), cmp.Compare(a.node.ID, b.node.ID))
	})
	p.nodes = make([]*structs.Node, len(list))
	for i, l := range list {
		p.nodes[i] = l.node
	}
	sortBySize(going)
	p.going = going
	return nil
}

// sortBySize sorts the largest first.
func sortBySize(allocs []*structs.Allocation) {
	slices.SortStableFunc(allocs, func(a, b *structs.Allocation) int {
		return cmp.Compare(allocSize(b), allocSize(a))
	})
}

// allocSize orders the allocations of one node by their CPU and memory.
func allocSize(alloc *structs.Allocation) int64 {
	if alloc.AllocatedResources == nil {
		return 0
	}
	used := alloc.AllocatedResources.Comparable()
	return used.Flattened.Cpu.CpuShares + used.Flattened.Memory.MemoryMB
}
