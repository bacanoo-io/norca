// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	"github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/hashicorp/raft"
)

// Snapshot types of the quota tables. They use the same numbers as the Raft
// message types assigned to quotas to avoid collisions between features
// developed in parallel.
const (
	QuotaSpecSnapshot  SnapshotType = 66
	QuotaUsageSnapshot SnapshotType = 67
)

// applyQuotaSpecUpsert is used to upsert a set of quota specifications.
func (n *nomadFSM) applyQuotaSpecUpsert(msgType structs.MessageType, buf []byte, index uint64) interface{} {
	defer metrics.MeasureSince([]string{"server", "fsm", "apply_quota_spec_upsert"}, time.Now())
	var req structs.QuotaSpecUpsertRequest
	if err := structs.Decode(buf, &req); err != nil {
		panic(fmt.Errorf("failed to decode request: %v", err))
	}

	if err := n.state.UpsertQuotaSpecsExpected(msgType, index, req.Quotas, req.ExpectedModifyIndex); err != nil {
		// A refused check-and-set is an answer for the writer, not an
		// error of the servers.
		if structs.IsIndexConflictError(err) {
			n.logger.Debug("UpsertQuotaSpecs refused", "error", err)
		} else {
			n.logger.Error("UpsertQuotaSpecs failed", "error", err)
		}
		return err
	}

	// A changed quota may allow blocked evaluations to make progress.
	for _, spec := range req.Quotas {
		n.blockedEvals.UnblockQuota(spec.Name, index)
	}
	return nil
}

// applyQuotaSpecDelete is used to delete a set of quota specifications.
func (n *nomadFSM) applyQuotaSpecDelete(msgType structs.MessageType, buf []byte, index uint64) interface{} {
	defer metrics.MeasureSince([]string{"server", "fsm", "apply_quota_spec_delete"}, time.Now())
	var req structs.QuotaSpecDeleteRequest
	if err := structs.Decode(buf, &req); err != nil {
		panic(fmt.Errorf("failed to decode request: %v", err))
	}

	if err := n.state.DeleteQuotaSpecs(msgType, index, req.Names); err != nil {
		n.logger.Error("DeleteQuotaSpecs failed", "error", err)
		return err
	}
	return nil
}

// allocQuota returns the quota object associated with the allocation, or
// an empty string if the allocation's namespace has no quota.
func (n *nomadFSM) allocQuota(allocID string) (string, error) {
	alloc, err := n.state.AllocByID(nil, allocID)
	if err != nil {
		return "", err
	}
	if alloc == nil {
		return "", nil
	}

	ns, err := n.state.NamespaceByName(nil, alloc.Namespace)
	if err != nil {
		return "", err
	}
	if ns == nil {
		return "", nil
	}
	return ns.Quota, nil
}

// unblockQuotasForPlanResults unblocks the evaluations waiting on the quotas
// of allocations stopped or preempted by a plan. Usage is released as soon as
// the plan marks an allocation as terminal, which is not always followed by
// a client update (for example for allocations on lost nodes).
func (n *nomadFSM) unblockQuotasForPlanResults(req *structs.ApplyPlanResultsRequest, index uint64) {
	if !n.blockedEvals.Enabled() {
		return
	}

	quotas := make(map[string]struct{})
	for _, id := range allocsEndedByPlan(req) {
		quota, err := n.allocQuota(id)
		if err != nil {
			n.logger.Error("looking up quota associated with alloc failed", "alloc_id", id, "error", err)
			continue
		}
		if quota != "" {
			quotas[quota] = struct{}{}
		}
	}
	for quota := range quotas {
		n.blockedEvals.UnblockQuota(quota, index)
	}
}

// allocsEndedByPlan returns the IDs of the allocations that the plan stops, preempts
// or marks lost.
func allocsEndedByPlan(req *structs.ApplyPlanResultsRequest) []string {
	ids := make([]string, 0, len(req.AllocsStopped)+len(req.AllocsPreempted)+len(req.NodePreemptions))
	for _, diff := range req.AllocsStopped {
		ids = append(ids, diff.ID)
	}
	for _, diff := range req.AllocsPreempted {
		ids = append(ids, diff.ID)
	}
	for _, alloc := range req.NodePreemptions {
		ids = append(ids, alloc.ID)
	}
	for _, alloc := range req.Alloc {
		if alloc.TerminalStatus() {
			ids = append(ids, alloc.ID)
		}
	}
	return ids
}

// quotasReducedInPlace returns the quotas of the allocations that the plan
// updates in place and that use less of them than before, for example when
// memory_max does not count any more. It has to be called before the plan is
// written.
func (n *nomadFSM) quotasReducedInPlace(req *structs.ApplyPlanResultsRequest) []string {
	if !n.blockedEvals.Enabled() {
		return nil
	}
	quotas := []string{}
	for _, allocs := range [][]*structs.Allocation{req.AllocsUpdated, req.Alloc} {
		for _, alloc := range allocs {
			if alloc == nil || alloc.TerminalStatus() {
				continue // new ones have no usage yet, stopped ones are looked at later
			}
			quota, err := n.allocQuota(alloc.ID)
			if err != nil {
				n.logger.Error("looking up quota associated with alloc failed", "alloc_id", alloc.ID, "error", err)
				continue
			}
			if quota == "" || slices.Contains(quotas, quota) {
				continue
			}
			existing, err := n.state.AllocByID(nil, alloc.ID)
			if err != nil || existing == nil {
				continue
			}
			change := structs.AllocQuotaResources(alloc).Sub(structs.AllocQuotaResources(existing))
			if min(change.CPU, change.MemoryMB, change.MemoryMaxMB) < 0 {
				quotas = append(quotas, quota)
			}
		}
	}
	return quotas
}

// quotasOfLiveAllocs returns the quotas of the allocations that are not
// terminal, that is, of those that still count against a quota.
func (n *nomadFSM) quotasOfLiveAllocs(allocIDs []string) []string {
	if !n.blockedEvals.Enabled() {
		return nil
	}
	quotas := []string{}
	for _, id := range allocIDs {
		alloc, err := n.state.AllocByID(nil, id)
		if err != nil || alloc == nil || alloc.TerminalStatus() {
			continue
		}
		quota, err := n.allocQuota(id)
		if err != nil {
			n.logger.Error("looking up quota associated with alloc failed", "alloc_id", id, "error", err)
			continue
		}
		if quota != "" && !slices.Contains(quotas, quota) {
			quotas = append(quotas, quota)
		}
	}
	return quotas
}

// restoreQuotaSnapshot restores a quota specification or usage record.
func restoreQuotaSnapshot(snapType SnapshotType, restore *state.StateRestore, dec *codec.Decoder) error {
	switch snapType {
	case QuotaSpecSnapshot:
		spec := new(structs.QuotaSpec)
		if err := dec.Decode(spec); err != nil {
			return err
		}
		return restore.QuotaSpecRestore(spec)
	case QuotaUsageSnapshot:
		usage := new(structs.QuotaUsage)
		if err := dec.Decode(usage); err != nil {
			return err
		}
		return restore.QuotaUsageRestore(usage)
	default:
		return fmt.Errorf("unrecognized quota snapshot type: %v", snapType)
	}
}

// persistQuotas persists the quota specifications and usages.
func (s *nomadSnapshot) persistQuotas(sink raft.SnapshotSink, encoder *codec.Encoder) error {
	ws := memdb.NewWatchSet()
	specs, err := s.snap.QuotaSpecs(ws, state.SortDefault)
	if err != nil {
		return err
	}
	for raw := specs.Next(); raw != nil; raw = specs.Next() {
		spec := raw.(*structs.QuotaSpec)
		sink.Write([]byte{byte(QuotaSpecSnapshot)})
		if err := encoder.Encode(spec); err != nil {
			return err
		}
	}

	usages, err := s.snap.QuotaUsages(ws, state.SortDefault)
	if err != nil {
		return err
	}
	for raw := usages.Next(); raw != nil; raw = usages.Next() {
		usage := raw.(*structs.QuotaUsage)
		sink.Write([]byte{byte(QuotaUsageSnapshot)})
		if err := encoder.Encode(usage); err != nil {
			return err
		}
	}
	return nil
}
