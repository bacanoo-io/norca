// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/shoenig/test/must"
)

// TestStateDB_GetAllAllocations_DamagedEntries asserts that stored entries
// the client cannot restore (no job, or a job without the alloc's group) are
// reported as errors of their allocation instead of panicking the client.
func TestStateDB_GetAllAllocations_DamagedEntries(t *testing.T) {
	ci.Parallel(t)

	for _, db := range []StateDB{setupBadgerStateDB(t), setupBoltStateDB(t)} {
		t.Run(db.Name(), func(t *testing.T) {
			good := mock.Alloc()
			noJob := mock.Alloc()
			noJob.Job = nil
			noGroup := mock.Alloc()
			noGroup.TaskGroup = "missing"

			must.NoError(t, db.PutAllocation(good))
			must.NoError(t, db.PutAllocation(noJob))
			must.NoError(t, db.PutAllocation(noGroup))

			allocs, errs, err := db.GetAllAllocations()
			must.NoError(t, err)
			must.Len(t, 1, allocs)
			must.Eq(t, good.ID, allocs[0].ID)
			must.MapLen(t, 2, errs)
			must.MapContainsKeys(t, errs, []string{noJob.ID, noGroup.ID})
		})
	}
}
