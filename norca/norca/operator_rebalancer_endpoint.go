// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/bacanoo-io/norca/norca/norca/rebalancer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// errRebalancerNotSetUp is the error of a rebalancer call on a server whose
// rebalancer does not exist.
var errRebalancerNotSetUp = errors.New("the rebalancer is not set up")

// RebalancerStatus returns the status of the rebalancer of the region: its
// live configuration, its mode and its last pass. The leader answers, as only
// its rebalancer runs. It needs operator:read.
func (op *Operator) RebalancerStatus(args *structs.RebalancerStatusRequest, reply *structs.RebalancerStatusResponse) error {

	authErr := op.srv.Authenticate(op.ctx, args)
	// Only the leader runs the rebalancer: a stale read of a follower would
	// report an idle one.
	args.AllowStale = false
	if done, err := op.srv.forward("Operator.RebalancerStatus", args, args, reply); done {
		return err
	}
	op.srv.MeasureRPCRate("operator", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	rule, err := op.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if rule != nil && !rule.AllowOperatorRead() {
		return structs.ErrPermissionDenied
	}

	if op.srv.rebalancer == nil {
		return errRebalancerNotSetUp
	}
	reply.Status = op.srv.rebalancer.Report(op.srv.config.NodeName)
	if index, err := op.srv.fsm.State().LatestIndex(); err == nil {
		reply.Index = index
	}
	op.srv.setQueryMeta(&reply.QueryMeta)
	return nil
}

// RebalancerMove moves the work off one node by hand: the leader's
// rebalancer checks the node, plans its drain and, unless it is a dry run,
// starts it under its own identity, then supervises and restores it like a
// drain of its loop (rebalancer.Rebalancer.Move). It needs node:write. The
// call is audited with the requester; the drain itself is audited as the
// rebalancer's Node.UpdateDrain, and its meta names the requester.
//
// A refused move is no error: the reply carries the refusal
// (Result.RefusalKind and Result.Refusal). An error is a bad request (400),
// an unknown node (404), a leader that is losing or not yet holding its
// leadership (structs.ErrNoLeader, safe to retry: nothing was written), or
// a failed write; none of them publishes an event.
func (op *Operator) RebalancerMove(args *structs.RebalancerMoveRequest, reply *structs.RebalancerMoveResponse) (retErr error) {

	authErr := op.srv.Authenticate(op.ctx, args)
	if done, err := op.srv.forward("Operator.RebalancerMove", args, args, reply); done {
		return err
	}
	record := op.srv.auditCall("Operator.RebalancerMove", args)
	defer record.done(&retErr)
	op.srv.MeasureRPCRate("operator", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	rule, err := op.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if rule != nil && !rule.AllowNodeWrite() {
		return structs.ErrPermissionDenied
	}

	if args.NodeID == "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "missing node ID")
	}
	if err := validateRebalanceScope(args.Scope); err != nil {
		return structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
	}
	if op.srv.rebalancer == nil {
		return errRebalancerNotSetUp
	}

	result, err := op.srv.rebalancer.Move(op.srv.shutdownCtx, rebalancer.MoveRequest{
		NodeID:      args.NodeID,
		Scope:       args.Scope,
		DryRun:      args.DryRun,
		RequestedBy: rebalanceRequester(args.GetIdentity()),
	})
	switch {
	case errors.Is(err, rebalancer.ErrNodeNotFound):
		return structs.NewErrRPCCoded(http.StatusNotFound, err.Error())
	case errors.Is(err, rebalancer.ErrNotLeader):
		// The check at the entry of Move, or the applier's before its
		// write: nothing was written, so a retry is safe.
		return fmt.Errorf("%w: the rebalancer of this server is not the leader's", structs.ErrNoLeader)
	case err != nil:
		return err
	}

	reply.Result = result
	record.refused = result.RefusalKind
	if index, err := op.srv.fsm.State().LatestIndex(); err == nil {
		reply.Index = index
	}
	return nil
}

// validateRebalanceScope checks the scope of a manual move: "" (the
// configured scope), "datacenter" or "region". The text is that of
// rebalancer.Rebalancer.Move.
func validateRebalanceScope(scope string) error {
	switch scope {
	case "", rebalancer.ScopeDatacenter, rebalancer.ScopeRegion:
		return nil
	}
	return fmt.Errorf("scope must be %q or %q, not %q", rebalancer.ScopeDatacenter, rebalancer.ScopeRegion, scope)
}
