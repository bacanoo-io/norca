// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	trstate "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// damagedTaskDB is a state store that cannot read the state of any task.
type damagedTaskDB struct{ cstate.StateDB }

func (damagedTaskDB) GetTaskRunnerState(string, string) (*trstate.LocalState, *structs.TaskState, error) {
	return nil, nil, errors.New("the entry does not decode")
}

// The state of a task that does not read is not that of a task that never ran: the client
// keeps it.
func TestClient_RestoreKeepsUnreadableState(t *testing.T) {
	db := cstate.NewMemDB(hclog.NewNullLogger())
	c, cleanup := TestClient(t, func(conf *config.Config) {
		conf.DevMode = false
		conf.StateDBFactory = func(hclog.Logger, string) (cstate.StateDB, error) { return damagedTaskDB{db}, nil }
	})
	defer func() { _ = cleanup() }()

	alloc := mock.Alloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Driver = "mock_driver"
	must.NoError(t, db.PutAllocation(alloc))
	must.NoError(t, db.PutTaskRunnerLocalState(alloc.ID, task.Name, trstate.NewLocalState()))
	must.NoError(t, c.restoreState())

	allocs, _, err := db.GetAllAllocations()
	must.NoError(t, err)
	must.Len(t, 1, allocs)
	ls, _, err := db.GetTaskRunnerState(alloc.ID, task.Name)
	must.NoError(t, err)
	must.NotNil(t, ls)
	must.MapEmpty(t, c.getAllocRunners())
}
