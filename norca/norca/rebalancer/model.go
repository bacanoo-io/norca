// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Resources are the CPU (MHz) and memory (MB) the planner weighs.
type Resources struct {
	CPU, MemoryMB int64
}

// Node is a schedulable node of a unit, as the snapshot reads it.
type Node struct {
	ID, Name, Datacenter, Pool string

	// Capacity is the total of the node minus its reserved resources.
	Capacity Resources

	// Used is the sum of the resources of Allocs.
	Used Resources

	// Allocs are the non-terminal allocations of the node.
	Allocs []*Alloc

	// NotCandidate is the reason the node may not be drained, "" for a
	// candidate. Such a node may still receive allocations.
	NotCandidate string

	// NotCandidateKind is the kind of NotCandidate, "" for a candidate.
	NotCandidateKind SkipKind

	// Raw is the node of the state.
	Raw *structs.Node
}

// moving returns the allocations a drain moves off n.
func (n *Node) moving() []*Alloc {
	return slices.DeleteFunc(slices.Clone(n.Allocs), func(a *Alloc) bool { return a.Stays })
}

// staying returns the resources of the allocations a drain leaves on n: its
// Used once it is drained.
func (n *Node) staying() Resources {
	var r Resources
	for _, a := range n.Allocs {
		if a.Stays {
			r.CPU += a.Resources.CPU
			r.MemoryMB += a.Resources.MemoryMB
		}
	}
	return r
}

// Alloc is an allocation of a node of a unit.
type Alloc struct {
	ID, Namespace, JobID, Group string

	// Resources are what the allocation uses.
	Resources Resources

	// Stays is set for the allocations a drain leaves on the node: those of
	// system jobs, their CSI plugins included. The drain ignores only system
	// jobs, so a CSI plugin of any other job moves.
	Stays bool

	// Narrow is set when the group narrows the scope of the rebalancer to
	// the datacenter of the allocation.
	Narrow bool

	// Datacenters are the datacenters of the job.
	Datacenters []string

	// Current is the current version of the job, which the scheduler places the
	// replacement with; nil when the job is gone.
	Current *structs.Job

	// Raw is the allocation of the state.
	Raw *structs.Allocation
}

// Unit is what one pass plans for: a pool x datacenter with the datacenter
// scope, or a pool over all its datacenters with the region scope.
type Unit struct {
	Pool string

	// Datacenter is the datacenter of the unit, "*" with the region scope.
	Datacenter string

	// Scope is ScopeDatacenter or ScopeRegion.
	Scope string

	// Nodes are the schedulable nodes of the unit.
	Nodes []*Node
}
