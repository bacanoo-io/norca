// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import "net/url"

const (
	// NodeDrainPlanNoPlace is the kind of an allocation that no other node takes.
	NodeDrainPlanNoPlace = "no_place"

	// NodeDrainPlanVersionHeld is the kind of an allocation whose job waits for a
	// promotion or an approval, so that the scheduler does not place it yet.
	NodeDrainPlanVersionHeld = "version_held"
)

// NodeDrainPlan is what a drain of a node would leave without a place, at the time of
// the answer. Nothing is reserved. The allocations of system and sysbatch jobs are not
// looked at.
type NodeDrainPlan struct {
	NodeID string

	// Unplaced are the allocations without another place in the namespaces that
	// the caller may read, the largest first.
	Unplaced []*NodeDrainPlanAlloc

	// Hidden counts the ones in other namespaces by kind.
	Hidden map[string]int

	// Unchecked is how many allocations the servers did not look at, because the
	// time for the answer was over, or have a place only on nodes of which a new
	// leader has not heard yet. Only an answer with 0 is complete.
	Unchecked int

	// Unheard is how many of Unchecked have a place only on such nodes. It is 0
	// once the wait of a new leader for the first heartbeats is over: failover_heartbeat_ttl,
	// or longer with more than about 7,250 clients.
	Unheard int
}

// NodeDrainPlanAlloc is an allocation without another place.
type NodeDrainPlanAlloc struct {
	ID, Name, Namespace, JobID, TaskGroup string

	// Kind is NodeDrainPlanNoPlace or NodeDrainPlanVersionHeld.
	Kind string

	// Reason is what most of the nodes in the datacenters and the pool of the job
	// refuse it for, and Nodes how many. They are empty when there is no such node.
	Reason string
	Nodes  int
}

// DrainPlan asks which allocations of the node would have no other place if it were
// drained: a drain stops them at its deadline all the same. It changes nothing. It needs
// node:read, and read-job in a namespace to see the names there.
//
// The work that is still on nodes that drain already, or that leave the load balancers
// for it, gets its places first.
//
// A server makes a few of these answers at a time. More requests wait for some seconds,
// and are refused with a 429 then.
func (n *Nodes) DrainPlan(nodeID string, q *QueryOptions) (*NodeDrainPlan, *QueryMeta, error) {
	var resp NodeDrainPlan
	qm, err := n.client.query("/v1/node/"+url.PathEscape(nodeID)+"/drain/plan", &resp, q)
	if err != nil {
		return nil, nil, err
	}
	return &resp, qm, nil
}
