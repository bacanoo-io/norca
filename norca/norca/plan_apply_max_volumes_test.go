// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The limit of volumes of a node (MaxVolumes of the plugin) as the scheduler and the plan
// applier count it together. The node takes one volume.
func TestPlanApply_MaxVolumes(t *testing.T) {
	ci.Parallel(t)
	const mode = structs.CSIVolumeAccessModeMultiNodeSingleWriter
	asks := func(source string, perAlloc bool) func(*structs.Job) {
		return func(job *structs.Job) {
			job.TaskGroups[0].Volumes = csiRequest(source, mode)
			job.TaskGroups[0].Volumes["data"].PerAlloc = perAlloc
		}
	}
	world := func(t *testing.T, volumes ...string) *pairWorld {
		ci.Parallel(t)
		w := newPairWorld(t)
		must.Eq(t, 1, w.node.CSINodePlugins["csi"].NodeInfo.MaxVolumes)
		for _, id := range volumes {
			w.volume(id, mode)
		}
		return w
	}
	// apply applies the plan, if there is one, and returns how many allocations it placed
	apply := func(w *pairWorld, plan *structs.Plan) int {
		if plan == nil {
			return 0
		}
		return w.apply(plan)
	}

	t.Run("per_alloc, one plan", func(t *testing.T) {
		w := world(t, "a[0]", "a[1]", "a[2]")
		job := w.job("a", func(job *structs.Job) {
			asks("a", true)(job)
			job.TaskGroups[0].Count = 3
		})
		must.Eq(t, 1, apply(w, w.plan(w.snapshot(), w.eval(job))))
	})
	t.Run("two groups, one plan", func(t *testing.T) {
		w := world(t, "a", "b")
		job := w.job("a", func(job *structs.Job) {
			asks("a", false)(job)
			other := job.TaskGroups[0].Copy()
			other.Name, other.Volumes = "other", csiRequest("b", mode)
			job.TaskGroups = append(job.TaskGroups, other)
		})
		must.Eq(t, 1, apply(w, w.plan(w.snapshot(), w.eval(job))))
	})
	for name, perAlloc := range map[string]bool{"": false, ", per_alloc": true} {
		volumes := []string{"a", "b"}
		if perAlloc {
			volumes = []string{"a[0]", "b[0]"}
		}
		t.Run("one job after the other"+name, func(t *testing.T) {
			w := world(t, volumes...)
			first, second := w.eval(w.job("a", asks("a", perAlloc))), w.eval(w.job("b", asks("b", perAlloc)))
			must.Eq(t, 1, apply(w, w.plan(w.snapshot(), first)))
			must.Eq(t, 0, apply(w, w.plan(w.snapshot(), second)))
		})
		t.Run("two plans of one snapshot"+name, func(t *testing.T) {
			w := world(t, volumes...)
			evalA, evalB := w.eval(w.job("a", asks("a", perAlloc))), w.eval(w.job("b", asks("b", perAlloc)))
			snap := w.snapshot()
			first, second := w.plan(snap, evalA), w.plan(snap, evalB)
			must.NotNil(t, second)
			must.Eq(t, 1, apply(w, first))
			must.Eq(t, 0, apply(w, second), must.Sprint("the applier has to count the volume of the first plan"))
		})
	}
	t.Run("after the end and the release", func(t *testing.T) {
		w := world(t, "a", "b")
		first, second := w.eval(w.job("a", asks("a", false))), w.eval(w.job("b", asks("b", false)))
		must.Eq(t, 1, apply(w, w.plan(w.snapshot(), first)))
		allocs, err := w.state.AllocsByNode(nil, w.node.ID)
		must.NoError(t, err)
		must.Len(t, 1, allocs)
		for _, state := range []structs.CSIVolumeClaimState{structs.CSIVolumeClaimStateTaken, structs.CSIVolumeClaimStateReadyToFree} {
			must.NoError(t, w.state.CSIVolumeClaim(w.next(), allocs[0].Namespace, "a", &structs.CSIVolumeClaim{AllocationID: allocs[0].ID,
				NodeID: w.node.ID, Mode: structs.CSIVolumeClaimWrite, AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem, State: state}))
			ended := allocs[0].Copy()
			ended.ClientStatus = structs.AllocClientStatusComplete
			must.NoError(t, w.state.UpdateAllocsFromClient(structs.MsgTypeTestSetup, w.next(), []*structs.Allocation{ended}))
		}
		must.Eq(t, 1, apply(w, w.plan(w.snapshot(), second)))
	})
}
