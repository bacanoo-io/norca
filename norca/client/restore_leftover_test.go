// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	arstate "github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A start of the client removes what is stored of allocations that it does not have any more:
// values that were written after the deletion, and check results. What does not read stays.
func TestClient_RestoreRemovesLeftovers(t *testing.T) {
	db, err := cstate.NewBadgerStateDB(testlog.HCLogger(t), t.TempDir())
	must.NoError(t, err)
	result := &structs.CheckQueryResult{ID: "id", Status: structs.CheckSuccess}
	must.NoError(t, db.PutAcknowledgedState("deleted", &arstate.State{ClientStatus: "complete"}))
	must.NoError(t, db.PutCheckResult("deleted", result))
	damaged := mock.Alloc()
	damaged.Job = nil
	must.NoError(t, db.PutAllocation(damaged))
	must.NoError(t, db.PutCheckResult(damaged.ID, result))
	unstarted := mock.Alloc() // stored, and no task of it was
	must.NoError(t, db.PutAllocation(unstarted))
	must.NoError(t, db.PutCheckResult(unstarted.ID, result))

	c, cleanup := TestClient(t, func(conf *config.Config) {
		conf.DevMode = false
		conf.StateDBFactory = func(hclog.Logger, string) (cstate.StateDB, error) { return db, nil }
	})
	defer func() { _ = cleanup() }()

	allocs, errs, err := db.GetAllAllocations()
	must.NoError(t, err)
	must.SliceEmpty(t, allocs)
	must.MapLen(t, 1, errs)
	must.MapContainsKey(t, errs, damaged.ID)
	for name, store := range map[string]checkstore.Shim{"memory": c.checkStore, "disk": checkstore.NewStore(testlog.HCLogger(t), db)} {
		must.MapEmpty(t, store.List("deleted"), must.Sprint(name))
		must.MapEmpty(t, store.List(unstarted.ID), must.Sprint(name))
		must.MapLen(t, 1, store.List(damaged.ID), must.Sprint(name))
	}
}
