// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// minDatacenterChangeWindow is the shortest datacenterChangeWindow.
const minDatacenterChangeWindow = time.Hour

// datacenterChangeWindow returns how long after its last change
// (LastDrain.UpdatedAt, which the completion and a cancel set) a drain that no
// longer runs is looked at for datacenter changes. It is at least two intervals
// of the loop, so that a pass after the end of a drain sees it, unless the loop
// restarted meanwhile.
func datacenterChangeWindow(interval time.Duration) time.Duration {
	return max(minDatacenterChangeWindow, 2*interval)
}

// DatacenterChange is an allocation a drain of the rebalancer moved whose
// replacement runs in another datacenter. Its fields are those of
// structs.RebalancerDatacenterChange, the wire type.
type DatacenterChange struct {
	AllocID, Namespace, JobID, Group string

	// NodeID, NodeName and Datacenter are where the allocation ran.
	NodeID, NodeName, Datacenter string

	ReplacementAllocID    string
	ReplacementNodeID     string
	ReplacementNodeName   string
	ReplacementDatacenter string
}

// datacenterChanges returns the allocations the rebalancer's drains of nodes
// moved whose replacement runs in another datacenter, in the order of nodes and
// by allocation ID:
//   - The last drain of the node is the rebalancer's, and it runs or changed
//     last less than window ago.
//   - The allocation is marked for migration (DesiredTransition.Migrate), as
//     the drainer marks what it moves. One that was placed on the node after the
//     drain, or that a canceled drain did not reach, is replaced for another
//     reason. An operator's stop and an eviction of the allocation set the same
//     mark, and are not told apart.
//   - The mark is not that of an operator's move of the allocation (Alloc.Move):
//     it has the soft hint, which no drain writes, and keeps it when the drain
//     marks the allocation too.
//   - The replacement was created at or after the start of the drain. The start
//     is truncated to the second, so one created earlier in that second counts
//     too. Both times are from the clock of the leader.
//
// The datacenters are those the nodes have now, not those they had when the
// drain ran.
//
// The replacement is the direct one (Allocation.NextAllocation), wherever it
// moved later. The placement of a blocked evaluation after a migration that
// found no node is not found: the scheduler makes it a new allocation of the
// group, without a link to the one it stands in for.
//
// An allocation whose replacement, or the node of it, was garbage collected is
// left out.
//
// The list has no cap, unlike the skips: it is bounded by the marked allocations
// of the drains in the window.
func datacenterChanges(s StateReader, nodes []*structs.Node, now time.Time, window time.Duration) ([]DatacenterChange, error) {
	var out []DatacenterChange
	for _, n := range nodes {
		if !ownDrain(n) || (n.DrainStrategy == nil && now.Sub(n.LastDrain.UpdatedAt) >= window) {
			continue
		}
		allocs, err := s.AllocsByNode(nil, n.ID)
		if err != nil {
			return nil, fmt.Errorf("rebalancer: reading the allocations of node %s: %w", n.ID, err)
		}
		slices.SortFunc(allocs, func(a, b *structs.Allocation) int { return strings.Compare(a.ID, b.ID) })
		for _, a := range allocs {
			if a.NextAllocation == "" || !a.DesiredTransition.ShouldMigrate() {
				continue
			}
			if soft := a.DesiredTransition.MigrateHintSoft; soft != nil && *soft {
				continue
			}
			next, err := s.AllocByID(nil, a.NextAllocation)
			if err != nil {
				return nil, fmt.Errorf("rebalancer: reading the replacement of allocation %s: %w", a.ID, err)
			}
			if next == nil || next.CreateTime < n.LastDrain.StartedAt.UnixNano() {
				continue
			}
			target, err := s.NodeByID(nil, next.NodeID)
			if err != nil {
				return nil, fmt.Errorf("rebalancer: reading node %s: %w", next.NodeID, err)
			}
			if target == nil || target.Datacenter == n.Datacenter {
				continue
			}
			out = append(out, DatacenterChange{
				AllocID: a.ID, Namespace: a.Namespace, JobID: a.JobID, Group: a.TaskGroup,
				NodeID: n.ID, NodeName: n.Name, Datacenter: n.Datacenter,
				ReplacementAllocID: next.ID, ReplacementNodeID: target.ID, ReplacementNodeName: target.Name,
				ReplacementDatacenter: target.Datacenter,
			})
		}
	}
	return out, nil
}

// publishDatacenterChanges publishes the datacenter changes of p the previous
// pass of the same epoch did not have, by allocation, and remembers them. The
// lock pass must be held.
func (r *Rebalancer) publishDatacenterChanges(p *pass) {
	current := make(map[string]struct{}, len(p.changes))
	for _, c := range p.changes {
		current[c.AllocID] = struct{}{}
		if _, ok := r.prevChanges[c.AllocID]; ok {
			continue
		}
		n := p.nodes[c.NodeID]
		ev := p.event(n.NodePool, c.Datacenter, c.NodeID)
		ev.Scope = n.LastDrain.Meta[structs.DrainMetaRebalanceScope]
		ev.Allocs = []string{c.AllocID}
		ev.ReplacementAllocID = c.ReplacementAllocID
		ev.ReplacementNodeID = c.ReplacementNodeID
		ev.ReplacementDatacenter = c.ReplacementDatacenter
		ev.Reason = fmt.Sprintf("the replacement of allocation %s runs in datacenter %s, not %s",
			c.AllocID, c.ReplacementDatacenter, c.Datacenter)
		p.publish(structs.TypeRebalanceDatacenterChanged, ev)
	}
	r.prevChanges = current
}
