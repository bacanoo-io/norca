// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A stop of a stopped allocation is a finding. The note that its place is gone is none, once,
// and only when the job is stopped or its group removed.
func TestStoppedAgain_PlaceGone(t *testing.T) {
	ci.Parallel(t)
	const lost = "alloc is lost since its node is down"
	for name, tc := range map[string]struct {
		change      func(*structs.Job)
		before, now string
		found       int
	}{
		"job stopped":       {func(j *structs.Job) { j.Stop = true }, lost, descPlaceGone, 0},
		"group removed":     {func(j *structs.Job) { j.TaskGroups[0].Name = "other" }, lost, descPlaceGone, 0},
		"a second time":     {func(j *structs.Job) { j.Stop = true }, descPlaceGone, descPlaceGone, 1},
		"the job runs":      {func(*structs.Job) {}, lost, descPlaceGone, 1},
		"batch job":         {func(j *structs.Job) { j.Stop, j.Type = true, structs.JobTypeBatch }, lost, descPlaceGone, 1},
		"another stop":      {func(j *structs.Job) { j.Stop = true }, lost, "alloc not needed due to job update", 1},
		"no job in the end": {nil, lost, descPlaceGone, 1},
	} {
		t.Run(name, func(t *testing.T) {
			st := state.TestStateStore(t)
			a := mock.Alloc()
			a.DesiredStatus, a.DesiredDescription, a.ClientStatus = structs.AllocDesiredStatusStop, tc.before, structs.AllocClientStatusLost
			must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 10, []*structs.Allocation{a}))
			if tc.change != nil {
				job := a.Job.Copy()
				tc.change(job)
				must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 11, nil, job))
			}
			seen, err := st.Snapshot()
			must.NoError(t, err)
			plan := &structs.Plan{Job: a.Job, NodeUpdate: map[string][]*structs.Allocation{}}
			plan.AppendStoppedAlloc(a, tc.now, "", "")
			must.Len(t, tc.found, stoppedAgain(seen, plan))
		})
	}
}
