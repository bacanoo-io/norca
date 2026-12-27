// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	trstate "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

func pendingStart() *trstate.LocalState {
	ls := trstate.NewLocalState()
	ls.PendingStart = &drivers.TaskStart{
		ID: "alloc/task/1234", AllocID: "alloc", Name: "task", TaskDir: "/allocs/alloc/task", CgroupPath: "/sys/fs/cgroup/norca.slice/alloc.task.scope",
	}
	return ls
}

// Every store keeps the start that a client was about to do, and forgets it with the next write.
func TestStateDB_PendingStart(t *testing.T) {
	ci.Parallel(t)
	testDB(t, func(t *testing.T, db StateDB) {
		must.NoError(t, db.PutTaskRunnerLocalState("alloc", "task", pendingStart()))
		ls, _, err := db.GetTaskRunnerState("alloc", "task")
		must.NoError(t, err)
		must.Eq(t, pendingStart().PendingStart, ls.PendingStart)

		must.NoError(t, db.PutTaskRunnerLocalState("alloc", "task", trstate.NewLocalState()))
		ls, _, err = db.GetTaskRunnerState("alloc", "task")
		must.NoError(t, err)
		must.Nil(t, ls.PendingStart)
	})
}

// BenchmarkStateDB_PendingStart is the write that each start of a task has more.
func BenchmarkStateDB_PendingStart(b *testing.B) {
	for name, open := range map[string]NewStateDBFunc{"badger": NewBadgerStateDB, "boltdb": NewBoltStateDB} {
		b.Run(name, func(b *testing.B) {
			db, err := open(hclog.NewNullLogger(), b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			states := []*trstate.LocalState{pendingStart(), trstate.NewLocalState()}
			for i := 0; b.Loop(); i++ {
				if err := db.PutTaskRunnerLocalState("alloc", "task", states[i%2]); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
