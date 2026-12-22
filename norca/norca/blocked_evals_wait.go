// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// An evaluation can wait for something that is no change of a node, of a quota
// or of a neighbour: that a volume is given back, or that the scheduler may do
// what its configuration did not allow. Without a wake-up of its own it waited
// until something unrelated happened. Each of them has a name here, a
// blockedWait, and wakes only the evaluations that wait for it.

// blockedWait names something that an evaluation can wait for.
type blockedWait string

// memoryMaxWait is waited for by work whose memory_max does not fit into its
// quota: without memory oversubscription only its memory counts.
const memoryMaxWait blockedWait = "memory_max"

// volumeWait is waited for by work that asks for a CSI volume whose claims do
// not let it in.
func volumeWait(namespace, volumeID string) blockedWait {
	return blockedWait("volume/" + namespace + "/" + volumeID)
}

// preemptionWait is waited for by work of the job type that found no room on
// the nodes: preemption can make it.
func preemptionWait(jobType string) blockedWait {
	return blockedWait("preemption/" + jobType)
}

// volumeClaimReasons are the reasons the scheduler records for a node when the
// claims of a CSI volume are in the way.
var volumeClaimReasons = []string{
	scheduler.FilterConstraintCSIVolumeInUseTemplate,
	scheduler.FilterConstraintCSIVolumeGCdAllocationTemplate,
	scheduler.FilterConstraintCSIVolumeOtherNodeTemplate,
	scheduler.FilterConstraintCSIVolumeNoWriteTemplate, // a claim as a reader
}

// blockedWaits returns what the evaluation waits for, as its failed placements
// record it.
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
	return out
}

// waitsFor returns all that decides what wakes the evaluation but for the node
// classes: a class that it does not know wakes it.
func waitsFor(eval *structs.Evaluation) map[string]bool {
	out := map[string]bool{"quota/" + eval.QuotaLimitReached: true}
	for group, metric := range eval.FailedTGAllocs {
		if metric != nil {
			out[fmt.Sprintf("group/%s/%t", group, groupWaitsForNode(metric))] = true
		}
	}
	for _, wait := range blockedWaits(eval) {
		out[string(wait)] = true
	}
	for _, namespace := range colocateTargets(eval) {
		out["colocate/"+namespace] = true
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
	for _, wait := range happened {
		b.waitIndexes[wait] = index
	}
	b.unblockMatching(func(eval *structs.Evaluation) bool {
		return slices.ContainsFunc(blockedWaits(eval), func(wait blockedWait) bool {
			return slices.Contains(happened, wait)
		})
	})
}

// missedWait reports whether something that the evaluation waits for happened
// while it was in the scheduler. It is called with the lock held.
func (b *BlockedEvals) missedWait(eval *structs.Evaluation) bool {
	return slices.ContainsFunc(blockedWaits(eval), func(wait blockedWait) bool {
		return eval.SnapshotIndex < b.waitIndexes[wait]
	})
}

// unblockMatching unblocks the evaluations for which waits returns true. It is
// called with the lock held.
func (b *BlockedEvals) unblockMatching(waits func(*structs.Evaluation) bool) {
	unblocked := make(map[*structs.Evaluation]string)
	for _, tracked := range []map[string]wrappedEval{b.captured, b.escaped} {
		for _, wrapped := range tracked {
			if waits(wrapped.eval) {
				unblocked[wrapped.eval] = wrapped.token
				b.remove(wrapped.eval)
			}
		}
	}
	if len(unblocked) > 0 {
		b.evalBroker.EnqueueAll(unblocked)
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
