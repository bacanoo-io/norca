// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// An evaluation can wait for something that is no change of a node or of a
// quota: that a neighbour is placed or ends, that a volume is given back, or that the
// scheduler may do what its configuration did not allow. Without a wake-up of its
// own it waited until something unrelated happened. Each of them is a blockedWait,
// and wakes only the evaluations that wait for it.

// blockedWait names something that an evaluation can wait for.
type blockedWait struct{ kind, scope, name string }

// memoryMaxWait is waited for by work whose memory_max does not fit into its
// quota: without memory oversubscription only its memory counts.
var memoryMaxWait = blockedWait{kind: "memory_max"}

// volumeWait is waited for by work that asks for a CSI volume whose claims do
// not let it in.
func volumeWait(namespace, volumeID string) blockedWait {
	return blockedWait{blockedWaitVolume, namespace, volumeID}
}

const blockedWaitVolume = "volume"

// preemptionWait is waited for by work of the job type that found no room on
// the nodes: preemption can make it.
func preemptionWait(jobType string) blockedWait {
	return blockedWait{kind: "preemption", name: jobType}
}

// colocateWait is waited for by work with a required colocate rule on
// allocations of the namespace.
func colocateWait(namespace string) blockedWait {
	return blockedWait{kind: "colocate", scope: namespace}
}

// separateWait is waited for by work with a required separate rule on allocations
// of the namespace.
func separateWait(namespace string) blockedWait {
	return blockedWait{kind: "separate", scope: namespace}
}

// separateRuleWait is the selector of the rule of a separateWait. UnblockSeparated wakes
// those whose rule selects what ended.
func separateRuleWait(namespace, selector string) blockedWait {
	return blockedWait{blockedWaitSeparateRule, namespace, selector}
}

const blockedWaitSeparateRule = "separate rule"

// volumeClaimReasons are the reasons the scheduler records for a node when the
// claims of a CSI volume are in the way.
var volumeClaimReasons = []string{
	scheduler.FilterConstraintCSIVolumeInUseTemplate,
	scheduler.FilterConstraintCSIVolumeGCdAllocationTemplate,
	scheduler.FilterConstraintCSIVolumeOtherNodeTemplate,
	scheduler.FilterConstraintCSIVolumeNoWriteTemplate, // a claim as a reader
}

// blockedWaits returns what the evaluation waits for, each once, as its failed
// placements record it.
func blockedWaits(eval *structs.Evaluation) []blockedWait {
	var out []blockedWait
	for _, metric := range eval.FailedTGAllocs {
		if metric == nil {
			continue
		}
		for reason := range metric.ConstraintFiltered {
			for _, template := range volumeClaimReasons {
				before, after, _ := strings.Cut(template, "%s")
				after, _, _ = strings.Cut(after, "%s")
				if rest, ok := strings.CutPrefix(reason, before); ok {
					if id, _, ok := strings.Cut(rest, after); ok {
						out = append(out, volumeWait(eval.Namespace, id))
						break
					}
				}
			}
		}
		if metric.NodesExhausted > 0 {
			out = append(out, preemptionWait(eval.Type))
		}
		for _, dimension := range metric.QuotaExhausted {
			if strings.HasPrefix(dimension, structs.QuotaDimensionMemoryMax+" ") {
				out = append(out, memoryMaxWait)
			}
		}
	}
	for _, target := range allocAffinityTargets(eval, structs.AllocAffinityKindColocate) {
		out = append(out, colocateWait(target.namespace))
	}
	for _, target := range allocAffinityTargets(eval, structs.AllocAffinityKindSeparate) {
		out = append(out, separateWait(target.namespace), separateRuleWait(target.namespace, target.selector))
	}
	slices.SortFunc(out, func(a, b blockedWait) int {
		return cmp.Or(strings.Compare(a.kind, b.kind), strings.Compare(a.scope, b.scope), strings.Compare(a.name, b.name))
	})
	return slices.Compact(out)
}

// waitsFor returns all that decides what wakes the evaluation but for the node
// classes: a class that it does not know wakes it.
func waitsFor(eval *structs.Evaluation) map[blockedWait]bool {
	out := map[blockedWait]bool{{kind: "quota", name: eval.QuotaLimitReached}: true}
	for group, metric := range eval.FailedTGAllocs {
		if metric != nil {
			out[blockedWait{kind: "group", scope: strconv.FormatBool(groupWaitsForNode(metric)), name: group}] = true
		}
	}
	for _, wait := range blockedWaits(eval) {
		out[wait] = true
	}
	for _, class := range eval.DeviceShortClasses {
		out[blockedWait{kind: "devices", name: class}] = true
	}
	return out
}

// UnblockWaiting unblocks the evaluations that wait for one of the given
// things, which happened at the index.
func (b *BlockedEvals) UnblockWaiting(happened []blockedWait, index uint64) {
	if len(happened) == 0 {
		return
	}
	b.l.Lock()
	defer b.l.Unlock()
	if !b.enabled {
		return
	}
	unblocked := make(map[*structs.Evaluation]string)
	for _, wait := range happened {
		b.waitIndexes[wait] = index
		b.wake(wait, unblocked)
	}
	if len(unblocked) > 0 {
		b.evalBroker.EnqueueAll(unblocked)
	}
}

// wake takes the evaluations that wait for the given thing out of the tracker and adds
// them to unblocked. It is called with the lock held.
func (b *BlockedEvals) wake(wait blockedWait, unblocked map[*structs.Evaluation]string) {
	for id := range b.waiting[wait] {
		wrapped, ok := b.captured[id]
		if !ok {
			wrapped = b.escaped[id]
		}
		unblocked[wrapped.eval] = wrapped.token
		b.remove(wrapped.eval)
	}
}

// noteWait notes that something an evaluation can wait for happened at the index,
// for the evaluations that block later.
func (b *BlockedEvals) noteWait(wait blockedWait, index uint64) {
	b.l.Lock()
	defer b.l.Unlock()
	if b.enabled {
		b.waitIndexes[wait] = max(b.waitIndexes[wait], index)
	}
}

// missedWait reports whether something that the evaluation waits for happened
// while it was in the scheduler. It is called with the lock held.
func (b *BlockedEvals) missedWait(eval *structs.Evaluation, waits []blockedWait) bool {
	return slices.ContainsFunc(waits, func(wait blockedWait) bool {
		return eval.SnapshotIndex < b.waitIndexes[wait]
	})
}

// addWaits notes what a tracked evaluation waits for. It is called with the lock
// held.
func (b *BlockedEvals) addWaits(evalID string, waits []blockedWait) {
	for _, wait := range waits {
		if b.waiting[wait] == nil {
			b.waiting[wait] = make(map[string]struct{})
			if wait.kind == blockedWaitSeparateRule {
				first := separateRuleWait(wait.scope, structs.AllocAffinityFirst(wait.name))
				if b.separateRules[first] == nil {
					b.separateRules[first] = make(map[string]struct{})
				}
				b.separateRules[first][wait.name] = struct{}{}
			}
		}
		b.waiting[wait][evalID] = struct{}{}
	}
}

// removeWaits takes back addWaits. It is called with the lock held.
func (b *BlockedEvals) removeWaits(evalID string, waits []blockedWait) {
	for _, wait := range waits {
		delete(b.waiting[wait], evalID)
		if len(b.waiting[wait]) == 0 {
			delete(b.waiting, wait)
			if wait.kind == blockedWaitSeparateRule {
				first := separateRuleWait(wait.scope, structs.AllocAffinityFirst(wait.name))
				delete(b.separateRules[first], wait.name)
				if len(b.separateRules[first]) == 0 {
					delete(b.separateRules, first)
				}
			}
		}
	}
}

// claimVolume writes the claim of a CSI volume. A release that lets others in
// unblocks the evaluations that wait for the volume.
func (n *nomadFSM) claimVolume(index uint64, req *structs.CSIVolumeClaimRequest) error {
	namespace := req.RequestNamespace()
	volume := func() *structs.CSIVolume {
		if req.State != structs.CSIVolumeClaimStateReadyToFree || !n.blockedEvals.Enabled() {
			return nil
		}
		vol, err := n.state.CSIVolumeByID(nil, namespace, req.VolumeID)
		if err != nil {
			n.logger.Error("looking up a released CSI volume failed", "volume_id", req.VolumeID, "error", err)
		}
		return vol
	}

	before := volume()
	if err := n.state.CSIVolumeClaim(index, namespace, req.VolumeID, req.ToClaim()); err != nil {
		return err
	}
	after := volume()
	if before == nil || after == nil {
		return nil
	}
	// The end of a reader that leaves others behind lets nobody in.
	unused := len(after.ReadClaims)+len(after.WriteClaims) == 0
	if unused || !before.HasFreeWriteClaims() && after.HasFreeWriteClaims() {
		n.blockedEvals.UnblockWaiting([]blockedWait{volumeWait(namespace, req.VolumeID)}, index)
	}
	return nil
}

// noteVolumeChanges tells the tracker when the volumes that a restored evaluation
// waits for changed last. It does not know what happened before it was on, so a
// claim that was released around a change of the leader would wake nobody. An
// evaluation that is older than the change is tried once more when it blocks, also
// when the change was no release.
func (s *Server) noteVolumeChanges(eval *structs.Evaluation) {
	for _, wait := range blockedWaits(eval) {
		if wait.kind != blockedWaitVolume {
			continue
		}
		vol, err := s.fsm.State().CSIVolumeByID(nil, wait.scope, wait.name)
		if err != nil {
			s.logger.Error("looking up the volume of a blocked evaluation failed", "volume_id", wait.name, "eval_id", eval.ID, "error", err)
			continue
		}
		if vol != nil {
			s.blockedEvals.noteWait(wait, vol.ModifyIndex)
		}
	}
}

// memoryOversubscriptionEnds reports whether one of the node pools gives its
// allocations no memory_max any more once it is written.
func (n *nomadFSM) memoryOversubscriptionEnds(pools []*structs.NodePool) bool {
	_, config, err := n.state.SchedulerConfig()
	if err != nil {
		n.logger.Error("looking up the scheduler configuration failed", "error", err)
		return false
	}
	for _, pool := range pools {
		before, err := n.state.NodePoolByName(nil, pool.Name)
		if err != nil {
			n.logger.Error("looking up a node pool failed", "node_pool", pool.Name, "error", err)
			continue
		}
		if structs.MemoryOversubscriptionEnabled(config, before) && !structs.MemoryOversubscriptionEnabled(config, pool) {
			return true
		}
	}
	return false
}

// schedulerConfigWaits returns what a change of the scheduler configuration
// allows. Another algorithm orders the nodes that fit and makes none fit, and
// memory oversubscription only adds to the usage of a quota.
func schedulerConfigWaits(before, after *structs.SchedulerConfiguration) []blockedWait {
	if before == nil || after == nil {
		return nil
	}
	var out []blockedWait
	was, is := before.PreemptionConfig, after.PreemptionConfig
	for _, preemption := range []struct {
		jobType string
		was, is bool
	}{
		{structs.JobTypeService, was.ServiceSchedulerEnabled, is.ServiceSchedulerEnabled},
		{structs.JobTypeBatch, was.BatchSchedulerEnabled, is.BatchSchedulerEnabled},
		{structs.JobTypeSystem, was.SystemSchedulerEnabled, is.SystemSchedulerEnabled},
		{structs.JobTypeSysBatch, was.SysBatchSchedulerEnabled, is.SysBatchSchedulerEnabled},
	} {
		if !preemption.was && preemption.is {
			out = append(out, preemptionWait(preemption.jobType))
		}
	}
	if before.MemoryOversubscriptionEnabled && !after.MemoryOversubscriptionEnabled {
		out = append(out, memoryMaxWait)
	}
	return out
}
