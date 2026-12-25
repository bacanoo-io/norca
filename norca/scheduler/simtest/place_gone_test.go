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

// The note that the place of an allocation is gone is right once, and only when the service job is
// stopped or its group removed. A stop of a stopped allocation is a finding whatever is noted.
func TestWrongPlacesGone(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		change func(*structs.Job)
		noted  bool
		found  int
	}{
		"job stopped":       {change: func(j *structs.Job) { j.Stop = true }},
		"group removed":     {change: func(j *structs.Job) { j.TaskGroups[0].Name = "other" }},
		"a second time":     {change: func(j *structs.Job) { j.Stop = true }, noted: true, found: 1},
		"the job runs":      {change: func(*structs.Job) {}, found: 1},
		"batch job":         {change: func(j *structs.Job) { j.Stop, j.Type = true, structs.JobTypeBatch }, found: 1},
		"no job in the end": {found: 1},
	} {
		t.Run(name, func(t *testing.T) {
			st := state.TestStateStore(t)
			a := mock.Alloc()
			a.DesiredStatus, a.ClientStatus, a.PlaceGone = structs.AllocDesiredStatusStop, structs.AllocClientStatusLost, tc.noted
			must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 10, []*structs.Allocation{a}))
			if tc.change != nil {
				job := a.Job.Copy()
				tc.change(job)
				must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 11, nil, job))
			}
			seen, err := st.Snapshot()
			must.NoError(t, err)
			plan := &structs.Plan{Job: a.Job, NodeUpdate: map[string][]*structs.Allocation{}, PlacesGone: []string{a.ID}}
			must.Len(t, tc.found, wrongPlacesGone(seen, plan))
			plan.AppendStoppedAlloc(a, "alloc not needed due to job update", "", "")
			must.Len(t, 1, stoppedAgain(seen, plan))
		})
	}
}
