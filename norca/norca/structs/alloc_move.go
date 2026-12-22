// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

// AllocMoveRequest asks the leader to move one allocation: to stop it like a
// migration and to place its replacement on NodeID, or in Datacenter. With
// neither the servers choose another node of its datacenter; both together are
// refused.
type AllocMoveRequest struct {
	AllocID, NodeID, Datacenter string

	// DryRun asks for the checks only.
	DryRun bool

	// Force accepts what a move may lose or change: the refusals of the kinds
	// version_change, data_loss and batch_restart. It passes no other one.
	Force bool

	WriteRequest
}

// AllocMoveResponse is the answer to AllocMoveRequest. A refused move is no
// error: the result carries the refusal.
type AllocMoveResponse struct {
	Result *AllocMoveResult
	WriteMeta
}

// AllocMoveResult is the outcome of the move of an allocation.
type AllocMoveResult struct {
	AllocID, Namespace, JobID, Group string

	// NodeID, NodeName and Datacenter are where the allocation runs.
	NodeID, NodeName, Datacenter string

	// TargetNodeID, TargetNodeName and TargetDatacenter are the node the
	// checks chose. With a datacenter hint the scheduler may choose another
	// one of it. In a move that was refused before a node was chosen they are
	// what the request asked for, "" for the rest.
	TargetNodeID, TargetNodeName, TargetDatacenter string

	// HintNodeID and HintDatacenter are the placement hint of the
	// replacement: one of them is set once a node was chosen.
	HintNodeID, HintDatacenter string

	// ScoreBefore and ScoreAfter are the scores of the allocation for the
	// preferences of its job, on its node and on the target. They say nothing
	// unless Scored is set: its node may not fit the job any more.
	Scored                  bool
	ScoreBefore, ScoreAfter float64

	// DryRun is that of the request. Forced is set when Force accepted
	// something, and Moved when the move was written.
	DryRun, Forced, Moved bool

	// Warnings are what Force accepted. In a refused result they are everything
	// Force would have to accept, and empty when Force would not help.
	Warnings []string

	// Unchecked is what the checks cannot know, as whether the target can reach
	// a CSI volume with requested topologies only. It is empty in a refusal that
	// Force would not help.
	Unchecked []string

	// RequestedBy is the identity that asked, "anonymous" without one.
	RequestedBy string

	// EvalID is the evaluation that places the replacement, "" unless Moved.
	EvalID string

	// RefusalKind and Refusal are set when the move was refused, "" otherwise.
	RefusalKind, Refusal string
}
