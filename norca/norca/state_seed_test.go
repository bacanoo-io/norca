// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// seedSecondStore puts an allocation and its job into the state store of a
// second test server, at the indexes 999 (job) and 1003 (allocation). A
// state store sets fields on the objects it is given, so this store gets
// copies of its own: an object it shared with the store of the first server
// would be written by both, a data race.
func seedSecondStore(t *testing.T, store *state.StateStore, alloc *structs.Allocation) {
	t.Helper()
	own := alloc.Copy() // copies the job of the allocation too
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 999, nil, own.Job))
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1003, []*structs.Allocation{own}))
}
