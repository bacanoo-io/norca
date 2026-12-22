// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import "time"

const (
	// TopicRebalance is the event stream topic of the decisions of the
	// rebalancer. The events are not written to Raft: the leader that runs
	// the rebalancer publishes them.
	TopicRebalance Topic = "Rebalance"

	// TypeRebalancePlanned is a drain the planner chose.
	TypeRebalancePlanned = "RebalancePlanned"
	// TypeRebalanceSkipped is a unit or a node the rebalancer left alone,
	// with the reason. It is published when the skip is new. A refused manual
	// move, of a node or of an allocation, is one too.
	TypeRebalanceSkipped = "RebalanceSkipped"
	// TypeRebalanceStarted is a rebalance drain that was started.
	TypeRebalanceStarted = "RebalanceStarted"
	// TypeRebalanceCanceled is a rebalance drain that was canceled.
	TypeRebalanceCanceled = "RebalanceCanceled"
	// TypeRebalanceRestored is a node made eligible again after its
	// rebalance drain completed.
	TypeRebalanceRestored = "RebalanceRestored"
	// TypeRebalanceDatacenterChanged is an allocation a rebalance drain moved
	// whose replacement runs in another datacenter. It is published once in a
	// run of the loop. A new leader, a reload that changes the configuration
	// and a manual move that starts the loop of a disabled rebalancer begin a
	// new run, which publishes the changes still in the status
	// (RebalancerPass.DatacenterChanges) again.
	TypeRebalanceDatacenterChanged = "RebalanceDatacenterChanged"
	// TypeRebalanceAllocMoved is an allocation an operator moved (Alloc.Move):
	// it is marked and its evaluation is written. Where the scheduler placed
	// the replacement is told by the events of the allocation.
	TypeRebalanceAllocMoved = "RebalanceAllocMoved"
)

// RebalanceEvent is the payload of the events of TopicRebalance.
type RebalanceEvent struct {
	// Time is when the pass that made the decision ran.
	Time time.Time

	// NodePool and Datacenter are those of the node, or of the unit for a
	// skip without a node; Datacenter is "*" for a unit with the region
	// scope.
	NodePool, Datacenter string

	// NodeID and NodeName name the node, "" for a skip of a whole unit.
	NodeID, NodeName string

	// Scope is the scope of the drain: "datacenter" or "region".
	Scope string

	// Fragmentation is the fragmentation of the unit now, and
	// ExpectedFragmentation the one the planner expects after the drain.
	Fragmentation, ExpectedFragmentation float64

	// ExpectedImprovement is by how much the drain enlarges the largest free
	// block of CPU or of memory on one node of the unit, whichever grows
	// more, as a share of the capacity of the drained node. 0 when the node
	// stays ineligible after the drain.
	ExpectedImprovement float64

	// Utilization is the utilization of the node.
	Utilization float64

	// ExpectedScoreChange is the sum of the changes of the scores the scheduler
	// gives the moving allocations for their preferences, negative for a loss.
	ExpectedScoreChange float64

	// MaxScoreLoss is the largest loss of score of one allocation, 0 for none.
	MaxScoreLoss float64

	// Allocs are the IDs of the allocations the drain moves, the replaced
	// allocation of a RebalanceDatacenterChanged, or the allocation of an
	// Alloc.Move.
	Allocs []string

	// ReplacementAllocID, ReplacementNodeID and ReplacementDatacenter are the
	// replacement of a RebalanceDatacenterChanged and where it runs, "" for
	// the other events.
	ReplacementAllocID, ReplacementNodeID, ReplacementDatacenter string

	// TargetNodeID and TargetDatacenter are where an Alloc.Move sends the
	// allocation, "" for the other events. TargetNodeID is "" when it may go
	// to any node of the datacenter. In a refused one they are what is known of
	// the target.
	TargetNodeID, TargetDatacenter string

	// Reason explains the decision: the reason of the drain, of the skip or
	// of the cancel.
	Reason string

	// ReasonKind is the stable kind of Reason, for example "utilization" or
	// "drain_timeout": the numbers in a reason change at every pass, its kind
	// does not. "" for an event with no kind.
	ReasonKind string

	// DryRun is set when the rebalancer runs in dry-run mode and wrote
	// nothing, and for every event of a manual move of a node or of an
	// allocation asked as a dry run; the dry-run mode does not hold back the
	// move of an allocation. On a RebalanceDatacenterChanged it is the mode of
	// the pass that reports the change, not of the drain: it is also set for a
	// replacement of a real drain when the dry-run mode was turned on after
	// its start.
	DryRun bool

	// RequestedBy is the identity that asked for a manual move of a node or of
	// an allocation, "anonymous" for a request without one; "" for an event of
	// the loop.
	RequestedBy string

	// BlockedWork is the work a drain is planned or started for with the trigger
	// "blocked", as "<namespace>/<job>/<group>@<version>"; "" for the other
	// events, with the other trigger and for a manual move.
	BlockedWork string
}

// EventKey returns the key of the event: the node ID, or
// "<pool>/<datacenter>" for a skip without a node.
func (e *RebalanceEvent) EventKey() string {
	if e.NodeID != "" {
		return e.NodeID
	}
	return e.NodePool + "/" + e.Datacenter
}

// EventFilterKeys returns the filter keys of the event: the pool and the
// datacenter.
func (e *RebalanceEvent) EventFilterKeys() []string {
	return []string{e.NodePool, e.Datacenter}
}
