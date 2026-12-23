// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"cmp"
	"maps"
	"slices"
	"sync"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An allocation claims its CSI volumes when it starts on its client. Until then a
// volume looks free, although an allocation is on its way to it. So the claims that
// allocations of other jobs are about to make count as made: the volume is what it will
// be. The allocations of the own job do not count here, as their claims do not keep the
// job out either; csi_snmw.go has those of a volume that stays on one node.

// CSIVolumeUses has the CSI volumes of one state as they are with these claims, for the
// checks of any number of nodes and allocations: the users of a volume are counted once.
// It is safe for concurrent use.
type CSIVolumeUses struct {
	state State

	lock    sync.Mutex
	volumes map[csiVolumeForJob]func() (*structs.CSIVolume, error)

	// plugins are the plugins of the volumes that were looked up for the limit of a
	// node, "" for one that does not exist.
	plugins map[structs.NamespacedID]string
}

// csiVolumeForJob is a volume as one job finds it: its own allocations do not count.
type csiVolumeForJob struct {
	namespace, jobID, volumeID string
}

// NewCSIVolumeUses returns the volumes of the state, which must not change as long as they
// are used.
func NewCSIVolumeUses(state State) *CSIVolumeUses {
	return &CSIVolumeUses{state: state, volumes: make(map[csiVolumeForJob]func() (*structs.CSIVolume, error)),
		plugins: make(map[structs.NamespacedID]string)}
}

// volume returns the volume with the claims that allocations of other jobs are about to
// make on it, nil when there is none with the ID. It is shared: nobody may change it.
func (u *CSIVolumeUses) volume(namespace, jobID, volumeID string) (*structs.CSIVolume, error) {
	key := csiVolumeForJob{namespace, jobID, volumeID}
	u.lock.Lock()
	get, ok := u.volumes[key]
	if !ok {
		get = sync.OnceValues(func() (*structs.CSIVolume, error) {
			vol, err := u.state.CSIVolumeByID(nil, namespace, volumeID)
			if err != nil || vol == nil {
				return nil, err
			}
			return vol, u.addUnclaimed(vol, namespace, jobID)
		})
		u.volumes[key] = get
	}
	u.lock.Unlock()
	return get() // others wait only for the volume that they need
}

// pluginOf returns the ID of the plugin of a volume, "" when there is no such volume.
func (u *CSIVolumeUses) pluginOf(id structs.NamespacedID) (string, error) {
	u.lock.Lock()
	defer u.lock.Unlock()
	if plugin, ok := u.plugins[id]; ok {
		return plugin, nil
	}
	vol, err := u.state.CSIVolumeByID(nil, id.Namespace, id.ID)
	if err != nil {
		return "", err
	}
	plugin := ""
	if vol != nil {
		plugin = vol.PluginID
	}
	u.plugins[id] = plugin
	return plugin, nil
}

// addUnclaimed adds to the volume, which has to be a copy, the claims that allocations of
// other jobs are about to make on it, the oldest allocation first.
func (u *CSIVolumeUses) addUnclaimed(vol *structs.CSIVolume, namespace, jobID string) error {
	if sharedByAll(vol) {
		return nil
	}
	allocs, err := u.state.AllocsByCSIVolume(nil, vol.Namespace, vol.ID)
	if err != nil {
		return err
	}
	allocs = slices.DeleteFunc(allocs, func(alloc *structs.Allocation) bool {
		own := alloc.Namespace == namespace && alloc.JobID == jobID
		return own || !CSIVolumeUnclaimed(vol, alloc)
	})
	slices.SortFunc(allocs, func(a, b *structs.Allocation) int {
		return cmp.Or(cmp.Compare(a.CreateIndex, b.CreateIndex), cmp.Compare(a.ID, b.ID))
	})

	for _, alloc := range allocs {
		for _, req := range alloc.Job.LookupTaskGroup(alloc.TaskGroup).Volumes {
			if req.Type != structs.VolumeTypeCSI || req.VolumeID(alloc.Name) != vol.ID {
				continue
			}
			mode := structs.CSIVolumeClaimWrite
			if req.ReadOnly {
				mode = structs.CSIVolumeClaimRead
			}
			// One that is refused, because of a claim before it, takes nothing
			_ = vol.Claim(&structs.CSIVolumeClaim{AllocationID: alloc.ID, NodeID: alloc.NodeID, Mode: mode,
				AccessMode: req.AccessMode, AttachmentMode: req.AttachmentMode, State: structs.CSIVolumeClaimStateTaken}, alloc)
		}
		if sharedByAll(vol) {
			return nil // the first claim gave the volume its mode
		}
	}
	return nil
}

// sharedByAll returns whether the volume is in a mode in which no claim keeps another one
// off it, on any node: who else uses it does not matter.
func sharedByAll(vol *structs.CSIVolume) bool {
	return vol.AccessMode == structs.CSIVolumeAccessModeMultiNodeReader ||
		vol.AccessMode == structs.CSIVolumeAccessModeMultiNodeMultiWriter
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
// plan applied before, with the uses of the volumes in it, which all nodes of the plan
// share. It is the same check, so on the state of the scheduler no plan of it is refused.
func CheckCSIVolumes(state State, uses *CSIVolumeUses, plan *structs.Plan, node *structs.Node) (bool, string) {
	placed := plan.NodeAllocation[node.ID]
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

		// The plan as the scheduler had it: with the allocations before this one. Those of
		// other nodes matter only for a volume that has to stay on one node.
		made := &structs.Plan{Job: plan.Job, NodeUpdate: plan.NodeUpdate, NodePreemptions: plan.NodePreemptions,
			NodeAllocation: map[string][]*structs.Allocation{}}
		if asksForSingleNode(tg) {
			made.NodeAllocation = maps.Clone(plan.NodeAllocation)
		}
		made.NodeAllocation[node.ID] = placed[:i]

		checker := NewCSIVolumeChecker(NewEvalContext(nil, state, made, log.NewNullLogger()))
		checker.uses = uses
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

func asksForSingleNode(tg *structs.TaskGroup) bool {
	for _, req := range tg.Volumes {
		if req.Type == structs.VolumeTypeCSI && structs.IsSingleNodeMultiWriterMode(req.AccessMode) {
			return true
		}
	}
	return false
}
