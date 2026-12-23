// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"cmp"
	"slices"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An allocation claims its CSI volumes when it starts on its client. Until then a
// volume looks free, although an allocation is on its way to it. So the claims that
// allocations of other jobs are about to make count as made: the volume is what it will
// be. The allocations of the own job do not count here, as their claims do not keep the
// job out either; csi_snmw.go has those of a volume that stays on one node.

// withUnclaimed adds to the volume, which has to be a copy, the claims that allocations
// of other jobs are about to make on it.
func (c *CSIVolumeChecker) withUnclaimed(vol *structs.CSIVolume) error {
	claims, ok := c.unclaimed[vol.ID]
	if !ok {
		var err error
		if claims, err = c.unclaimedUses(vol); err != nil {
			return err
		}
		if c.unclaimed == nil {
			c.unclaimed = make(map[string][]*structs.CSIVolumeClaim)
		}
		c.unclaimed[vol.ID] = claims
	}
	for _, claim := range claims {
		// One that is refused, because of a claim before it, takes nothing
		_ = vol.Claim(claim, &structs.Allocation{ID: claim.AllocationID})
	}
	return nil
}

// unclaimedUses returns the claims that allocations of other jobs are about to make on
// the volume, the oldest allocation first.
func (c *CSIVolumeChecker) unclaimedUses(vol *structs.CSIVolume) ([]*structs.CSIVolumeClaim, error) {
	allocs, err := c.ctx.State().AllocsByCSIVolume(nil, vol.Namespace, vol.ID)
	if err != nil {
		return nil, err
	}
	allocs = slices.DeleteFunc(allocs, func(alloc *structs.Allocation) bool {
		own := alloc.Namespace == c.namespace && alloc.JobID == c.jobID
		return own || !CSIVolumeUnclaimed(vol, alloc)
	})
	slices.SortFunc(allocs, func(a, b *structs.Allocation) int {
		return cmp.Or(cmp.Compare(a.CreateIndex, b.CreateIndex), cmp.Compare(a.ID, b.ID))
	})

	var claims []*structs.CSIVolumeClaim
	for _, alloc := range allocs {
		for _, req := range alloc.Job.LookupTaskGroup(alloc.TaskGroup).Volumes {
			if req.Type != structs.VolumeTypeCSI || req.VolumeID(alloc.Name) != vol.ID {
				continue
			}
			mode := structs.CSIVolumeClaimWrite
			if req.ReadOnly {
				mode = structs.CSIVolumeClaimRead
			}
			claims = append(claims, &structs.CSIVolumeClaim{AllocationID: alloc.ID, NodeID: alloc.NodeID, Mode: mode,
				AccessMode: req.AccessMode, AttachmentMode: req.AttachmentMode, State: structs.CSIVolumeClaimStateTaken})
		}
	}
	return claims, nil
}

// CSIVolumeUnclaimed returns whether an allocation that asks for the volume has yet to
// claim it. Its tasks start after the claim: one that runs without a claim has given it
// back already, and only the report of its client is late.
func CSIVolumeUnclaimed(vol *structs.CSIVolume, alloc *structs.Allocation) bool {
	if alloc.TerminalStatus() ||
		alloc.ClientStatus != structs.AllocClientStatusPending && alloc.ClientStatus != structs.AllocClientStatusUnknown {
		return false
	}
	_, reads := vol.ReadClaims[alloc.ID]
	_, writes := vol.WriteClaims[alloc.ID]
	_, released := vol.PastClaims[alloc.ID]
	return !reads && !writes && !released
}

// CheckCSIVolumes returns whether the CSI volumes that the new allocations of the plan on
// the node ask for are there for them on the state, and why not otherwise. The scheduler
// checks that on the snapshot of its evaluation: two evaluations that run in parallel
// both see the volume free. The plan applier calls this on the state that holds every
// plan applied before. It is the same check, so on the state of the scheduler no plan
// of it is refused.
func CheckCSIVolumes(state State, plan *structs.Plan, node *structs.Node) (bool, string) {
	placed := plan.NodeAllocation[node.ID]
	var made *structs.Plan
	for i, alloc := range placed {
		if alloc.CreateIndex != 0 || alloc.TerminalStatus() {
			continue // it is on the node already
		}
		job := alloc.Job
		if job == nil {
			job = plan.Job
		}
		if job == nil {
			continue
		}
		tg := job.LookupTaskGroup(alloc.TaskGroup)
		if tg == nil || !asksForCSIVolume(tg) {
			continue
		}

		// The plan as the scheduler had it: with the allocations before this one
		if made == nil {
			made = &structs.Plan{Job: plan.Job, NodeUpdate: plan.NodeUpdate, NodePreemptions: plan.NodePreemptions,
				NodeAllocation: make(map[string][]*structs.Allocation, len(plan.NodeAllocation))}
			for nodeID, allocs := range plan.NodeAllocation {
				made.NodeAllocation[nodeID] = allocs
			}
		}
		made.NodeAllocation[node.ID] = placed[:i]

		checker := NewCSIVolumeChecker(NewEvalContext(nil, state, made, log.NewNullLogger()))
		checker.SetNamespace(alloc.Namespace)
		checker.SetJobID(alloc.JobID)
		checker.SetVolumes(alloc.Name, tg.Volumes)
		if ok, reason := checker.isFeasible(node); !ok {
			return false, reason
		}
	}
	return true, ""
}

func asksForCSIVolume(tg *structs.TaskGroup) bool {
	for _, req := range tg.Volumes {
		if req.Type == structs.VolumeTypeCSI {
			return true
		}
	}
	return false
}
