// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import "net/url"

// AllocMoveOptions are the target and the mode of the move of an allocation.
// With neither NodeID nor Datacenter the servers choose another node of the
// datacenter of the allocation; both together are refused with a 400.
type AllocMoveOptions struct {
	// NodeID is the full ID of the target node: the servers resolve no prefix.
	NodeID, Datacenter string

	// DryRun asks for the checks only, and writes nothing. Force accepts what
	// a move may lose or change: the refusals of the kinds version_change,
	// data_loss and batch_restart. It passes no other one.
	DryRun, Force bool
}

// AllocMoveResult is the outcome of the move of an allocation.
type AllocMoveResult struct {
	AllocID, Namespace, JobID, Group string

	// NodeID, NodeName and Datacenter are where the allocation runs.
	NodeID, NodeName, Datacenter string

	// TargetNodeID, TargetNodeName and TargetDatacenter are the node the checks
	// chose. With HintDatacenter it is only the best one at that moment: the
	// scheduler may choose another one of the datacenter. In a move that was
	// refused before a node was chosen they are what the request asked for.
	TargetNodeID, TargetNodeName, TargetDatacenter string

	// HintNodeID and HintDatacenter are the placement hint of the replacement:
	// one of them is set once a node was chosen. The hint is soft: when the
	// target has no room any more, the replacement goes elsewhere.
	HintNodeID, HintDatacenter string

	// ScoreBefore and ScoreAfter are the scores of the allocation for the
	// preferences of its job, on its node and on the target. They say nothing
	// unless Scored is set.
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

	// RequestedBy is the accessor ID of the caller, "anonymous" without one.
	RequestedBy string

	// EvalID is the evaluation that places the replacement, "" unless Moved.
	EvalID string

	// RefusalKind and Refusal are set when the move was refused, "" otherwise.
	RefusalKind, Refusal string
}

// Move stops an allocation like a migration and has its replacement placed on
// another node, see AllocMoveOptions. nil options are the zero ones: a move to
// another node of the same datacenter.
//
// It returns once the move is written, before the replacement is placed. A
// refused move is no error: the result carries RefusalKind and Refusal, and
// nothing was changed. The disruption budget of the group applies.
//
// After an error that is no answer of the server with a 4xx status the move may
// have been written all the same: look at the allocation before trying again.
func (a *Allocations) Move(allocID string, opts *AllocMoveOptions, q *WriteOptions) (*AllocMoveResult, *WriteMeta, error) {
	if opts == nil {
		opts = &AllocMoveOptions{}
	}
	var resp AllocMoveResult
	wm, err := a.client.put("/v1/allocation/"+url.PathEscape(allocID)+"/move", opts, &resp, q)
	if err != nil {
		return nil, nil, err
	}
	return &resp, wm, nil
}
