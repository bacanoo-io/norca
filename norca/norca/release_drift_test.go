// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A batch or sysbatch job of a release that is dead, or that the garbage
// collector of the jobs removed (core_sched.go jobGC), is no drift: Rigger
// planned every such release as an upgrade, and the apply ran the job again
// (review of fix/rigger-review-2026-12-01, item B3). A service job that is
// gone still is drift.
func TestRelease_DriftOfDoneJobs(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	job := func(id string, of func() *structs.Job) *structs.Job {
		j := of()
		j.ID, j.Name, j.Namespace = id, id, ""

		return j
	}

	sysbatch := func() *structs.Job {
		j := mock.BatchJob()
		j.Type = structs.JobTypeSysBatch

		return j
	}

	_, err := c.apply("default", "done", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "done"},
		Resources: []*structs.ReleaseResource{
			{Type: structs.ReleaseResourceJob, Job: job("collected-batch", mock.BatchJob)},
			{Type: structs.ReleaseResourceJob, Job: job("collected-sysbatch", sysbatch)},
			{Type: structs.ReleaseResourceJob, Job: job("dead-batch", mock.BatchJob)},
			{Type: structs.ReleaseResourceJob, Job: job("gone-service", mock.Job)},
		},
	})
	must.NoError(t, err)
	must.False(t, c.drift("default", "done").Drifted)

	store := c.srv.State()
	index, err := store.LatestIndex()
	must.NoError(t, err)

	// The garbage collector removes the batch jobs; a person the service.
	for _, id := range []string{"collected-batch", "collected-sysbatch", "gone-service"} {
		index++
		must.NoError(t, store.DeleteJob(index, "default", id))
	}

	// A batch job that is stopped is dead once its allocations end.
	live, err := store.JobByID(nil, "default", "dead-batch")
	must.NoError(t, err)

	stopped := live.Copy()
	stopped.Stop = true
	index++
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, index, nil, stopped))

	d := c.drift("default", "done")
	must.True(t, d.Drifted)
	names := make([]string, 0, len(d.Resources))
	for _, e := range d.Resources {
		names = append(names, e.Name+" "+e.Reason)
	}

	must.Len(t, 1, d.Resources, must.Sprintf("drifted: %v", names))
	must.Eq(t, "gone-service", d.Resources[0].Name)
	must.Eq(t, "missing", d.Resources[0].Reason)
}

// A resource a federation run holds is no drift, changed or gone: the
// release keeps it only until a run with PruneGuarded makes what is held,
// and Rigger applies a drifted release again, which would hold it again in
// a new revision at every run. A resource it does not hold drifts as before.
func TestRelease_DriftOfHeldResources(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	apply := func(resources ...*structs.ReleaseResource) {
		_, err := c.apply("default", "held", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "held"}, Resources: resources, Federation: true,
		})
		must.NoError(t, err)
	}
	kept := releaseNamespace("drift-kept", "v1")

	apply(kept, releaseNamespace("drift-held", "v1"))
	apply(kept)
	must.Eq(t, map[string]string{structs.ReleaseResourceNamespace + "/drift-held": releaseHeldNamespace}, heldResources(c.get("default", "held")))
	must.False(t, c.drift("default", "held").Drifted)

	// Somebody changes the namespace the release holds, then deletes it.
	c.putNamespace(&structs.Namespace{Name: "drift-held", Description: "changed by hand"})
	must.False(t, c.drift("default", "held").Drifted)

	c.dropNamespace("drift-held")
	must.False(t, c.drift("default", "held").Drifted)

	// The one it does not hold still drifts.
	c.putNamespace(&structs.Namespace{Name: "drift-kept", Description: "changed by hand"})
	resp := c.drift("default", "held")
	must.True(t, resp.Drifted)
	must.Len(t, 1, resp.Resources)
	must.Eq(t, "drift-kept", resp.Resources[0].Name)
}
