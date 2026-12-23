// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An allocation keeps others off a CSI volume from its placement on, before it has a
// claim (scheduler.CSIVolumeUnclaimed). When it ends without one, no release of a claim
// wakes the evaluations that wait for the volume: its end has to.

// unblockUnclaimedVolumes unblocks the evaluations that wait for a volume on which one of
// the allocations, which ended at the index, has no claim. The release of a claim wakes
// them otherwise.
func (n *nomadFSM) unblockUnclaimedVolumes(ended []*structs.Allocation, index uint64) {
	if !n.blockedEvals.Enabled() {
		return
	}
	var waits []blockedWait
	volumes := make(map[structs.NamespacedID]*structs.CSIVolume) // a lookup copies all claims
	for _, alloc := range ended {
		if alloc.Job == nil {
			continue
		}
		tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
		if tg == nil {
			continue
		}
		for _, req := range tg.Volumes {
			if req.Type != structs.VolumeTypeCSI {
				continue
			}
			id := req.VolumeID(alloc.Name)
			key := structs.NewNamespacedID(id, alloc.Namespace)
			vol, ok := volumes[key]
			if !ok {
				var err error
				if vol, err = n.state.CSIVolumeByID(nil, alloc.Namespace, id); err != nil {
					n.logger.Error("looking up the volume of an allocation that ended failed", "volume_id", id, "alloc_id", alloc.ID, "error", err)
					continue
				}
				volumes[key] = vol
			}
			if vol != nil && !hasClaim(vol, alloc.ID) {
				waits = append(waits, volumeWaits(alloc.Namespace, id)...)
			}
		}
	}
	n.blockedEvals.UnblockWaiting(waits, index)
}

func hasClaim(vol *structs.CSIVolume, allocID string) bool {
	_, reads := vol.ReadClaims[allocID]
	_, writes := vol.WriteClaims[allocID]
	return reads || writes
}

// volumeLastChange returns the index of the last change that can let someone onto the
// volume: of the volume itself, or the end of an allocation without a claim.
func volumeLastChange(s *state.StateStore, vol *structs.CSIVolume) (uint64, error) {
	allocs, err := s.AllocsByCSIVolume(nil, vol.Namespace, vol.ID)
	if err != nil {
		return 0, err
	}
	last := vol.ModifyIndex
	for _, alloc := range allocs {
		if alloc.TerminalStatus() && !hasClaim(vol, alloc.ID) {
			last = max(last, alloc.ModifyIndex)
		}
	}
	return last, nil
}
