// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	trstate "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
)

// Every store keeps that the state of a task was lost, and that nobody knows how it ended.
func TestStateDB_StateLost(t *testing.T) {
	ci.Parallel(t)
	testDB(t, func(t *testing.T, db StateDB) {
		for _, lost := range []bool{true, false} {
			ls := trstate.NewLocalState()
			ls.StateLost, ls.EndUnknown = lost, !lost
			must.NoError(t, db.PutTaskRunnerLocalState("alloc", "task", ls))
			stored, _, err := db.GetTaskRunnerState("alloc", "task")
			must.NoError(t, err)
			must.Eq(t, lost, stored.StateLost)
			must.Eq(t, !lost, stored.EndUnknown)
			must.Eq(t, lost, ls.Copy().StateLost)
			must.Eq(t, !lost, ls.Copy().EndUnknown)
		}
	})
}
