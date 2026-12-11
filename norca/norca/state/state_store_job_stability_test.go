// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// TestStateStore_UpdateJobStability_OlderVersion checks that marking a
// version other than the job's current one stable or unstable changes only
// that version's Stable flag: the job, its scaling policies and its version
// history stay as they are, and the next registration gets a new version
// number. Marking the current version still updates the job.
func TestStateStore_UpdateJobStability_OlderVersion(t *testing.T) {
	ci.Parallel(t)

	state := testStateStore(t)

	// Version 0 scales "web" between 1 and 5, version 1 between 1 and 10
	// and runs another command.
	v0, _ := mock.JobWithScalingPolicy()
	v0.TaskGroups[0].Scaling.Min, v0.TaskGroups[0].Scaling.Max = 1, 5
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 10, nil, v0.Copy()))
	v1 := v0.Copy()
	v1.TaskGroups[0].Scaling.Max = 10
	v1.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 11, nil, v1))

	current := func() *structs.Job {
		t.Helper()
		job, err := state.JobByID(nil, v0.Namespace, v0.ID)
		must.NoError(t, err)
		must.NotNil(t, job)
		return job
	}
	version := func(v uint64) *structs.Job {
		t.Helper()
		job, err := state.JobByIDAndVersion(nil, v0.Namespace, v0.ID, v)
		must.NoError(t, err)
		must.NotNil(t, job)
		return job
	}
	livePolicyMax := func() int64 {
		t.Helper()
		iter, err := state.ScalingPoliciesByJob(nil, v0.Namespace, v0.ID, "")
		must.NoError(t, err)
		var max []int64
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			max = append(max, raw.(*structs.ScalingPolicy).Max)
		}
		must.Len(t, 1, max)
		return max[0]
	}
	before := current()
	must.Eq(t, uint64(1), before.Version)
	must.Eq(t, int64(10), livePolicyMax())

	// Marking version 0 stable changes its flag only.
	must.NoError(t, state.UpdateJobStability(12, v0.Namespace, v0.ID, 0, true))
	must.True(t, version(0).Stable)
	after := current()
	must.Eq(t, uint64(1), after.Version)
	must.False(t, after.Stable)
	must.Eq(t, "/bin/other", after.TaskGroups[0].Tasks[0].Config["command"])
	must.Eq(t, before.ModifyIndex, after.ModifyIndex)
	must.Eq(t, int64(10), livePolicyMax())
	must.Eq(t, "/bin/other", version(1).TaskGroups[0].Tasks[0].Config["command"])

	// The next registration is version 2; versions 1 and 0 are kept.
	v2 := v1.Copy()
	v2.TaskGroups[0].Tasks[0].Config["command"] = "/bin/third"
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 13, nil, v2))
	must.Eq(t, uint64(2), current().Version)
	versions, err := state.JobVersionsByID(nil, v0.Namespace, v0.ID)
	must.NoError(t, err)
	must.Len(t, 3, versions)
	for i, want := range []uint64{2, 1, 0} {
		must.Eq(t, want, versions[i].Version)
	}
	must.Eq(t, "/bin/other", version(1).TaskGroups[0].Tasks[0].Config["command"])
	must.True(t, version(0).Stable)

	// Marking it unstable again changes its flag only.
	must.NoError(t, state.UpdateJobStability(14, v0.Namespace, v0.ID, 0, false))
	must.False(t, version(0).Stable)
	must.Eq(t, uint64(2), current().Version)

	// Marking the current version updates the job too.
	must.NoError(t, state.UpdateJobStability(15, v0.Namespace, v0.ID, 2, true))
	must.True(t, current().Stable)
	must.True(t, version(2).Stable)
	must.Eq(t, uint64(2), current().Version)
}
