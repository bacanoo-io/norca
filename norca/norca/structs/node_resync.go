// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

// The reasons of a node resync, and the descriptions and event types of the
// objects it writes.
const (
	// NodeResyncReasonLineage: the client reported another lineage than the
	// cluster's state.
	NodeResyncReasonLineage = "lineage"

	// NodeResyncReasonIndex: the client reported an index above the state's.
	NodeResyncReasonIndex = "index"

	// AllocClientDescResyncLost is the client description of an allocation
	// marked lost because its client resynced.
	AllocClientDescResyncLost = "the client resynced with this cluster (state of another history)"

	// TypeNodeResyncRequired is the event type of the resync mark.
	TypeNodeResyncRequired = "NodeResyncRequired"

	// TypeNodeResyncCompleted is the event type of the completed resync.
	TypeNodeResyncCompleted = "NodeResyncCompleted"
)

// StateOrigin is what a client reports of the state it last synced with:
// its lineage, the highest index it saw, and whether it resyncs itself.
type StateOrigin struct {
	Lineage    string
	Index      uint64
	AutoResync bool
}

// NodeResync is the open resync mark of a node (Node.Resync).
type NodeResync struct {
	// Lineage is the lineage the client must adopt.
	Lineage string

	// RequestedIndex is the index of the entry that committed the mark.
	RequestedIndex uint64

	// RequestedAt is the time of the mark in unix nanoseconds, display only.
	RequestedAt int64

	Reason string

	// Manual is set when auto_resync is false: nothing is marked lost.
	Manual bool

	// Reported is the origin the client reported.
	Reported StateOrigin
}

// Copy returns a copy of the mark; nil for nil.
func (r *NodeResync) Copy() *NodeResync {
	if r == nil {
		return nil
	}
	nr := *r
	return &nr
}

// NodeResyncRequest marks a node as resyncing with this cluster. The leader
// builds it; the FSM applies it from the request and the current state only.
type NodeResyncRequest struct {
	NodeID   string
	Reason   string
	Reported StateOrigin

	// Lineage is the lineage the client must adopt.
	Lineage string

	// AppliedIndex is the index the leader had applied when it built the
	// request.
	AppliedIndex uint64

	// Manual: auto_resync is false, nothing is marked lost.
	Manual bool

	// Lost are the allocations of the node marked lost.
	Lost []string

	// Evals are the evaluations of the jobs of the Lost allocations.
	Evals []*Evaluation

	NodeEvent *NodeEvent
	UpdatedAt int64
	WriteRequest
}

// NodeResyncReply is what the server tells a client with an open mark.
type NodeResyncReply struct {
	NodeID   string
	Reported StateOrigin
	Lineage  string

	// MarkIndex is the index of the entry that committed the mark.
	MarkIndex uint64
}
