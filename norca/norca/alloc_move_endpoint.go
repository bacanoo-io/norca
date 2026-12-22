// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	metrics "github.com/hashicorp/go-metrics"
	"github.com/hashicorp/raft"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/rebalancer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Move moves one allocation to a node or a datacenter: it checks on a snapshot
// that the scheduler can place the replacement there, then marks the allocation
// with the target and writes its evaluation, in one Raft entry that checks the
// job, the target and the disruption budget again (StateStore.EvictAlloc). It
// needs alloc-lifecycle in the namespace of the allocation, as a stop does. The
// caller learns the name and the datacenter of the target and why a node does not
// fit, without node:read: a plan of the job tells as much.
//
// A refused move is no error: the reply carries the refusal (Result.RefusalKind
// and Result.Refusal). An error is a bad request (400), an unknown allocation or
// node (404) or a failed read or write.
//
// The move is not a write of the rebalancer: it does not take its lock and works
// while the rebalancer is off or in dry-run mode. Only its events are on the topic
// of the rebalancer: one RebalanceAllocMoved, RebalanceSkipped for a refusal or
// RebalancePlanned for a dry run, and none for an error. The call is audited.
func (a *Alloc) Move(args *structs.AllocMoveRequest, reply *structs.AllocMoveResponse) (retErr error) {
	authErr := a.srv.Authenticate(a.ctx, args)
	if done, err := a.srv.forward("Alloc.Move", args, args, reply); done {
		return err
	}
	record := a.srv.auditCall("Alloc.Move", args)
	defer record.done(&retErr)
	a.srv.MeasureRPCRate("alloc", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	defer metrics.MeasureSince([]string{"server", "alloc", "move"}, time.Now())

	alloc, err := a.movingAlloc(args.AllocID)
	if err != nil {
		return err
	}

	// Moving is stopping: check for namespace alloc-lifecycle permissions. The
	// namespace is that of the allocation, never that of the request.
	allowNsOp := acl.NamespaceValidator(acl.NamespaceCapabilityAllocLifecycle)
	aclObj, err := a.srv.ResolveACL(args)
	if err != nil {
		return err
	} else if !allowNsOp(aclObj, alloc.Namespace) {
		return structs.ErrPermissionDenied
	}

	if args.NodeID != "" && args.Datacenter != "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "a move has a node or a datacenter as its target, not both")
	}

	// Servers that do not know the message type cannot apply it.
	if !ServersMeetMinimumNorcaVersion(a.srv.Members(), a.srv.Region(), false) {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"moving an allocation requires all servers to run Norca %s or later", minNorcaFeaturesVersion)
	}

	snap, err := a.srv.State().Snapshot()
	if err != nil {
		return err
	}
	result, target, err := rebalancer.PlanAllocMove(a.logger, snap, args)
	switch {
	case errors.Is(err, rebalancer.ErrNodeNotFound), structs.IsErrUnknownAllocation(err):
		return structs.NewErrRPCCoded(http.StatusNotFound, err.Error())
	case err != nil:
		return err
	}
	result.RequestedBy = cmp.Or(rebalanceRequester(args.GetIdentity()), structs.RebalanceRequesterAnonymous)

	if index, err := a.srv.State().LatestIndex(); err == nil {
		reply.Index = index
	}
	if result.RefusalKind == "" && !args.DryRun {
		index, err := a.writeMove(alloc, result, target)
		if err != nil {
			return err
		}
		if result.Moved {
			reply.Index = index
		}
	}
	reply.Result = result
	record.refused = result.RefusalKind

	// The pool of the node is only a filter key of the event.
	pool := ""
	if node, err := snap.NodeByID(nil, result.NodeID); err == nil && node != nil {
		pool = node.NodePool
	}
	a.srv.publishRebalanceEvent(allocMoveEvent(result, pool, time.Now()))
	return nil
}

// movingAlloc returns the allocation, or a coded error: 400 without an ID, 404
// for an unknown one, also for a prefix, which only a client resolves.
func (a *Alloc) movingAlloc(id string) (*structs.Allocation, error) {
	if id != "" && !helper.IsUUID(id) {
		return nil, structs.NewErrRPCCoded(http.StatusNotFound, structs.NewErrUnknownAllocation(id).Error())
	}
	alloc, err := getAlloc(a.srv.State(), id)
	switch {
	case errors.Is(err, structs.ErrMissingAllocID):
		return nil, structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
	case structs.IsErrUnknownAllocation(err):
		return nil, structs.NewErrRPCCoded(http.StatusNotFound, err.Error())
	}
	return alloc, err
}

// writeMove writes the move of the allocation to the target and sets Moved and
// EvalID of the result, or the refusal when something changed since the plan. It
// returns the index of the write. The error of a write that may still commit
// says that the outcome is unknown.
func (a *Alloc) writeMove(alloc *structs.Allocation, result *structs.AllocMoveResult, target *structs.AllocMoveTarget) (uint64, error) {
	if hook := a.srv.config.allocMoveBeforeWrite; hook != nil {
		hook()
	}

	// refuse replaces what was accepted: Force does not help here.
	refuse := func(r rebalancer.Refusal) {
		result.RefusalKind, result.Refusal = string(r.Kind), r.Reason
		result.Forced, result.Warnings, result.Unchecked = false, nil, nil
	}

	req := &structs.AllocEvictRequest{AllocID: alloc.ID, Eval: evictionEval(alloc), Move: target}
	// raftApply returns the FSM response error as its error.
	resp, index, err := a.srv.raftApply(structs.AllocEvictRequestType, req)
	switch {
	case errors.Is(err, structs.ErrDisruptionBudgetExceeded):
		refuse(rebalancer.Refusal{Kind: rebalancer.KindDisruptionBudget, Reason: err.Error()})
		return index, nil
	case errors.Is(err, structs.ErrAllocMoveChanged):
		refuse(rebalancer.Refusal{Kind: rebalancer.KindChanged, Reason: err.Error()})
		return index, nil
	case structs.IsErrUnknownAllocation(err):
		return 0, structs.NewErrRPCCoded(http.StatusNotFound, err.Error())
	case err != nil && moveOutcomeUnknown(err, index):
		a.logger.Error("the outcome of the write of a move is unknown", "alloc_id", alloc.ID, "error", err)
		return 0, fmt.Errorf("the outcome of the move is unknown, check the allocation: %w", err)
	case err != nil:
		a.logger.Error("AllocEvictRequest of a move failed", "alloc_id", alloc.ID, "error", err)
		return 0, err
	}

	if moved, _ := resp.(bool); moved {
		result.Moved, result.EvalID = true, req.Eval.ID
		return index, nil
	}

	// Nothing was written: the allocation ended or was marked since the plan.
	now, err := a.srv.State().AllocByID(nil, alloc.ID)
	if err != nil {
		return 0, err
	}
	refuse(nothingWritten(now))
	return index, nil
}

// moveOutcomeUnknown returns whether the entry of a write that failed with err
// may still be applied. index is that of the entry, 0 when Raft did not apply it:
// an applied entry that failed wrote nothing. Of the errors of Raft only those
// listed say that the entry has no effect; the others, as a lost leadership or a
// shutdown, leave it open. So does ErrAbortedByRestore: Raft gives it to the
// entries in flight before it creates the snapshot, and when that fails, they stay
// in the log.
func moveOutcomeUnknown(err error, index uint64) bool {
	if index != 0 {
		return false
	}
	for _, noEffect := range []error{
		raft.ErrNotLeader, raft.ErrEnqueueTimeout, raft.ErrLeadershipTransferInProgress,
	} {
		if errors.Is(err, noEffect) {
			return false
		}
	}
	return true
}

// nothingWritten returns the refusal of a move whose write wrote nothing: the
// allocation ended or was marked since the plan. now is the allocation after the
// write, nil when it was garbage collected.
func nothingWritten(now *structs.Allocation) rebalancer.Refusal {
	switch {
	case now == nil:
		return rebalancer.Refusal{
			Kind:   rebalancer.KindNotRunning,
			Reason: "the allocation does not run: it was garbage collected",
		}
	case now.TerminalStatus():
		return rebalancer.AllocNotRunning(now)
	default:
		return rebalancer.AllocAlreadyMoving(now)
	}
}

// evictionEval returns the evaluation that places the replacement of an
// allocation that is evicted or moved.
func evictionEval(alloc *structs.Allocation) *structs.Evaluation {
	now := time.Now().UTC().UnixNano()
	return &structs.Evaluation{
		ID:             uuid.Generate(),
		Namespace:      alloc.Namespace,
		Priority:       alloc.Job.Priority,
		Type:           alloc.Job.Type,
		TriggeredBy:    structs.EvalTriggerAllocStop,
		JobID:          alloc.Job.ID,
		JobModifyIndex: alloc.Job.ModifyIndex,
		Status:         structs.EvalStatusPending,
		CreateTime:     now,
		ModifyTime:     now,
	}
}

// allocMoveEvent returns the type and the event of the outcome of a move.
func allocMoveEvent(result *structs.AllocMoveResult, pool string, now time.Time) (string, *structs.RebalanceEvent) {
	ev := &structs.RebalanceEvent{
		Time: now, NodePool: pool, Datacenter: result.Datacenter,
		NodeID: result.NodeID, NodeName: result.NodeName,
		Allocs:           []string{result.AllocID},
		TargetNodeID:     result.TargetNodeID,
		TargetDatacenter: result.TargetDatacenter,
		DryRun:           result.DryRun,
		RequestedBy:      result.RequestedBy,
	}
	to := "node " + result.TargetNodeName
	if result.HintDatacenter != "" {
		// The scheduler chooses the node.
		ev.TargetNodeID = ""
		to = "datacenter " + result.HintDatacenter
	}
	if result.RefusalKind != "" {
		ev.Reason, ev.ReasonKind = result.Refusal, result.RefusalKind
		return structs.TypeRebalanceSkipped, ev
	}

	ev.Reason = fmt.Sprintf("allocation %s of %s/%s group %s moves from node %s to %s",
		result.AllocID, result.Namespace, result.JobID, result.Group, result.NodeName, to)
	if notes := slices.Concat(result.Warnings, result.Unchecked); len(notes) > 0 {
		ev.Reason += ": " + strings.Join(notes, "; ")
	}
	if result.DryRun {
		return structs.TypeRebalancePlanned, ev
	}
	return structs.TypeRebalanceAllocMoved, ev
}
