// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

// Why an allocation of a node would have no other place after a drain.
const (
	// DrainPlanNoPlace: no other node takes it.
	DrainPlanNoPlace = "no_place"

	// DrainPlanVersionHeld: the current version of its job waits for a promotion or
	// an approval, so the scheduler does not place it yet.
	DrainPlanVersionHeld = "version_held"
)

// NodeDrainPlan is what a drain of a node would leave without a place, at the time of
// the answer. Nothing is reserved. The allocations of system and sysbatch jobs are not
// looked at.
type NodeDrainPlan struct {
	NodeID string

	// Unplaced are the allocations without another place in the namespaces that
	// the caller may read, the largest first.
	Unplaced []*NodeDrainPlanAlloc

	// Hidden counts the ones in other namespaces by Kind. It says nothing else
	// about them.
	Hidden map[string]int

	// Unchecked is how many allocations were not looked at, because the time for
	// the answer was over, or have a place only on nodes of which a new leader has
	// not heard yet.
	Unchecked int

	// Unheard is how many of Unchecked have a place only on such nodes. It is 0
	// once the wait of a new leader for the first heartbeats is over: failover_heartbeat_ttl,
	// or longer with more than about 7,250 clients.
	Unheard int
}

// NodeDrainPlanAlloc is an allocation without another place.
type NodeDrainPlanAlloc struct {
	ID, Name, Namespace, JobID, TaskGroup string

	// Kind is DrainPlanNoPlace or DrainPlanVersionHeld.
	Kind string

	// Reason is what most of the nodes in the datacenters and the pool of the job
	// refuse it for, and Nodes how many. They are empty when there is no such node.
	Reason string
	Nodes  int
}

// NodeDrainPlanResponse is the answer to Node.DrainPlan.
type NodeDrainPlanResponse struct {
	Plan *NodeDrainPlan
	QueryMeta
}
