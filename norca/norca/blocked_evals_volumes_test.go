// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestBlockedEvals_WokenByEndWithoutClaim: a job waits for a volume that an allocation
// is about to claim. The allocation ends without having claimed it, so no release of a
// claim follows. The job that waits is placed, also when the end was around a change of
// the leader.
func TestBlockedEvals_WokenByEndWithoutClaim(t *testing.T) {
	ci.Parallel(t)
	ends := map[string]func(*waitServer, *structs.Job, *structs.Allocation){
		"its client reports it": func(w *waitServer, _ *structs.Job, alloc *structs.Allocation) {
			done := alloc.Copy()
			done.ClientStatus = structs.AllocClientStatusFailed
			w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{done}})
		},
		"a plan stops it": func(w *waitServer, _ *structs.Job, alloc *structs.Allocation) {
			w.apply(structs.ApplyPlanResultsRequestType, &structs.ApplyPlanResultsRequest{
				AllocUpdateRequest: structs.AllocUpdateRequest{Job: alloc.Job, AllocsStopped: []*structs.AllocationDiff{{
					ID: alloc.ID, DesiredDescription: "test"}}}})
		},
		"the reconcile after a restore": func(w *waitServer, _ *structs.Job, alloc *structs.Allocation) {
			w.apply(structs.RestoreReconcileRequestType, structs.RestoreReconcileRequest{Lost: []string{alloc.ID}, Now: 1})
		},
		"its client lost it": func(w *waitServer, _ *structs.Job, alloc *structs.Allocation) {
			w.apply(structs.NodeResyncRequestType, &structs.NodeResyncRequest{NodeID: alloc.NodeID, Lost: []string{alloc.ID},
				Reason: "test", UpdatedAt: time.Now().UnixNano()})
			node := w.node.Copy()
			node.Status = structs.NodeStatusReady
			w.apply(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{NodeID: node.ID, Status: node.Status})
		},
	}
	for name, end := range ends {
		for _, change := range []bool{false, true} {
			t.Run(map[bool]string{false: name, true: name + ", leader change"}[change], func(t *testing.T) {
				ci.Parallel(t)
				w := newWaitServer(t)
				owner, waiting := w.volumeJobs()
				w.register(owner)
				w.placed(owner)
				w.register(waiting)
				w.blocked()
				must.SliceEmpty(t, affLiveAllocs(t, w.s, waiting))

				// Its job is gone, so nothing takes the place of the allocation
				alloc := affLiveAllocs(t, w.s, owner)[0]
				w.apply(structs.JobBatchDeregisterRequestType, &structs.JobBatchDeregisterRequest{
					Jobs: map[structs.NamespacedID]*structs.JobDeregisterOptions{owner.NamespacedID(): {}}})
				if change {
					w.s.blockedEvals.SetEnabled(false)
				}
				end(w, owner, alloc)
				if change {
					w.s.blockedEvals.SetEnabled(true)
					must.NoError(t, w.s.restoreEvals())
				}
				w.placed(waiting)
			})
		}
	}
}
