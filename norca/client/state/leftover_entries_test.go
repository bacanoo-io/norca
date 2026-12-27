// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/shoenig/test/must"
	"go.etcd.io/bbolt"

	"github.com/bacanoo-io/norca/norca/ci"
	arstate "github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	trstate "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	"github.com/bacanoo-io/norca/norca/helper/boltdd"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A value that is written after its allocation was deleted gives an error of its own, so that
// the client can tell it from damage. The deletion takes it away, with all else.
func TestStateDB_WriteAfterDelete(t *testing.T) {
	ci.Parallel(t)
	testDB(t, func(t *testing.T, db StateDB) {
		alloc := mock.Alloc()
		must.NoError(t, db.PutAllocation(alloc))
		must.NoError(t, db.PutDeploymentStatus(alloc.ID, "", &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}))
		must.NoError(t, db.PutNetworkStatus(alloc.ID, &structs.AllocNetworkStatus{Address: "10.0.0.1"}))
		must.NoError(t, db.PutAcknowledgedState(alloc.ID, &arstate.State{ClientStatus: "complete"}))
		must.NoError(t, db.PutAllocVolumes(alloc.ID, &arstate.AllocVolumes{}))
		must.NoError(t, db.PutTaskRunnerLocalState(alloc.ID, "web", trstate.NewLocalState()))
		must.NoError(t, db.DeleteAllocationBucket(alloc.ID))

		health, err := db.GetDeploymentStatus(alloc.ID, "")
		must.NoError(t, err)
		must.Nil(t, health)
		network, err := db.GetNetworkStatus(alloc.ID)
		must.NoError(t, err)
		must.Nil(t, network)
		acknowledged, err := db.GetAcknowledgedState(alloc.ID)
		must.NoError(t, err)
		must.Nil(t, acknowledged)
		volumes, err := db.GetAllocVolumes(alloc.ID)
		must.NoError(t, err)
		must.Nil(t, volumes)

		if db.Name() == "memdb" {
			return // it has no entry of its own for an allocation
		}
		must.NoError(t, db.PutAllocation(alloc))
		must.NoError(t, db.DeleteAllocationBucket(alloc.ID))
		must.NoError(t, db.PutAcknowledgedState(alloc.ID, &arstate.State{ClientStatus: "complete"}))
		allocs, errs, err := db.GetAllAllocations()
		must.NoError(t, err)
		must.SliceEmpty(t, allocs)
		must.ErrorIs(t, errs[alloc.ID], ErrNoAllocation)
		must.NoError(t, db.DeleteAllocationBucket(alloc.ID))
		_, errs, err = db.GetAllAllocations()
		must.NoError(t, err)
		must.MapEmpty(t, errs)
	})
}

// An allocation that is stored under the ID of another one is damage.
func TestStateDB_OtherID(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.Alloc()
	entry := &allocEntry{Alloc: alloc}
	value, err := encodeValue(entry)
	must.NoError(t, err)

	badgerDB, boltDB := setupBadgerStateDB(t), setupBoltStateDB(t)
	must.NoError(t, badgerDB.db.Update(func(txn *badger.Txn) error { return txn.Set(allocKeyOf("other", allocNameAlloc), value) }))
	must.NoError(t, boltDB.db.Update(func(tx *boltdd.Tx) error {
		allocs, err := tx.CreateBucketIfNotExists(allocationsBucketName)
		if err != nil {
			return err
		}
		bucket, err := allocs.CreateBucketIfNotExists([]byte("other"))
		if err != nil {
			return err
		}
		return bucket.Put(allocKey, entry)
	}))
	for _, db := range []StateDB{badgerDB, boltDB} {
		allocs, errs, err := db.GetAllAllocations()
		must.NoError(t, err)
		must.SliceEmpty(t, allocs)
		must.ErrorContains(t, errs["other"], alloc.ID)
	}
}

// One check result that does not read does not hide the others.
func TestStateDB_DamagedCheckResult(t *testing.T) {
	ci.Parallel(t)
	badgerDB, boltDB := setupBadgerStateDB(t), setupBoltStateDB(t)
	for _, db := range []StateDB{badgerDB, boltDB} {
		for _, allocID := range []string{"a1", "a2", "a3"} {
			must.NoError(t, db.PutCheckResult(allocID, &structs.CheckQueryResult{ID: "id", Status: structs.CheckSuccess}))
		}
	}
	damaged := []byte{0xc1}
	must.NoError(t, badgerDB.db.Update(func(txn *badger.Txn) error { return txn.Set(checkKeyOf("a2", "id"), damaged) }))
	must.NoError(t, boltDB.DB().BoltDB().Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(checkResultsBucket).Put(keyForCheck("a2", "id"), damaged)
	}))
	for _, db := range []StateDB{badgerDB, boltDB} {
		results, err := db.GetCheckResults()
		must.NoError(t, err)
		must.MapLen(t, 2, results)
		must.MapContainsKeys(t, results, []string{"a1", "a3"})
	}
}

// After a write that failed the same value is written again: nobody knows what is stored.
func TestBadgerStateDB_FailedPut(t *testing.T) {
	ci.Parallel(t)
	db, err := NewBadgerStateDB(testlog.HCLogger(t), t.TempDir())
	must.NoError(t, err)
	s := db.(*BadgerStateDB)
	must.NoError(t, s.put([]byte("key"), "value"))
	must.MapContainsKey(t, s.hashes, "key")
	must.NoError(t, s.Close())
	must.Error(t, s.put([]byte("key"), "other"))
	must.MapNotContainsKey(t, s.hashes, "key")
}

// The first start of a client ended after it had made the file and before it wrote into it.
func TestBoltStateDB_InterruptedFirstStart(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	file, err := bbolt.Open(filepath.Join(dir, "state.db"), 0o600, nil)
	must.NoError(t, err)
	must.NoError(t, file.Close())
	for range 2 {
		db, err := NewBoltStateDB(testlog.HCLogger(t), dir)
		must.NoError(t, err)
		must.NoError(t, db.Upgrade())
		must.NoError(t, db.Close())
	}
}

// The error of a state with a damaged file says what is wrong and what to do.
func TestStateDB_DamagedFile(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		open NewStateDBFunc
		file string
	}{
		"badger": {NewBadgerStateDB, filepath.Join(stateDirName, badger.ManifestFilename)},
		"boltdb": {NewBoltStateDB, "state.db"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := tc.open(testlog.HCLogger(t), dir)
			must.NoError(t, err)
			must.NoError(t, db.PutAllocation(mock.Alloc()))
			must.NoError(t, db.Close())
			file := filepath.Join(dir, tc.file)
			must.NoError(t, os.WriteFile(file, make([]byte, 100), 0o600))
			_, err = tc.open(testlog.HCLogger(t), dir)
			must.ErrorContains(t, err, dir)
			must.ErrorContains(t, err, "to another place and start the agent again")
		})
	}
}
