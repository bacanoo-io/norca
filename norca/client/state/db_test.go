// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"
	"net/netip"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	arstate "github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	trstate "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	dmstate "github.com/bacanoo-io/norca/norca/client/devicemanager/state"
	"github.com/bacanoo-io/norca/norca/client/dynamicplugins"
	driverstate "github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager/state"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/badgerdb"
	"github.com/bacanoo-io/norca/norca/helper/boltdd"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/dgraph-io/badger/v4"
	"github.com/kr/pretty"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

// assert each implementation satisfies StateDB interface
var (
	_ StateDB = (*BadgerStateDB)(nil)
	_ StateDB = (*BoltStateDB)(nil)
	_ StateDB = (*MemDB)(nil)
	_ StateDB = (*NoopDB)(nil)
	_ StateDB = (*ErrDB)(nil)
)

func setupBadgerStateDB(t *testing.T) *BadgerStateDB {
	db, err := OpenBadgerStateDB(testlog.HCLogger(t), t.TempDir(), badgerdb.Options{})
	must.NoError(t, err)
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("error closing badger: %v", closeErr)
		}
	})
	return db
}

func setupBoltStateDB(t *testing.T) *BoltStateDB {
	db, err := NewBoltStateDB(testlog.HCLogger(t), t.TempDir())
	must.NoError(t, err)
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("error closing boltdb: %v", closeErr)
		}
	})
	return db.(*BoltStateDB)
}

func testDB(t *testing.T, f func(*testing.T, StateDB)) {
	dbs := []StateDB{
		setupBadgerStateDB(t),
		setupBoltStateDB(t),
		NewMemDB(testlog.HCLogger(t)),
	}

	for _, db := range dbs {
		t.Run(db.Name(), func(t *testing.T) {
			f(t, db)
		})
	}
}

// TestStateDB_Allocations asserts the behavior of GetAllAllocations, PutAllocation, and
// DeleteAllocationBucket for all operational StateDB implementations.
func TestStateDB_Allocations(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		require := require.New(t)

		// Empty database should return empty non-nil results
		allocs, errs, err := db.GetAllAllocations()
		require.NoError(err)
		require.NotNil(allocs)
		require.Empty(allocs)
		require.NotNil(errs)
		require.Empty(errs)

		// Put allocations
		alloc1 := mock.Alloc()
		alloc2 := mock.BatchAlloc()

		require.NoError(db.PutAllocation(alloc1))
		require.NoError(db.PutAllocation(alloc2))

		// Retrieve them
		allocs, errs, err = db.GetAllAllocations()
		require.NoError(err)
		require.NotNil(allocs)
		require.Len(allocs, 2)
		for _, a := range allocs {
			switch a.ID {
			case alloc1.ID:
				if !reflect.DeepEqual(a, alloc1) {
					pretty.Ldiff(t, a, alloc1)
					t.Fatalf("alloc %q unequal", a.ID)
				}
			case alloc2.ID:
				if !reflect.DeepEqual(a, alloc2) {
					pretty.Ldiff(t, a, alloc2)
					t.Fatalf("alloc %q unequal", a.ID)
				}
			default:
				t.Fatalf("unexpected alloc id %q", a.ID)
			}
		}
		require.NotNil(errs)
		require.Empty(errs)

		// Add another
		alloc3 := mock.SystemAlloc()
		require.NoError(db.PutAllocation(alloc3))
		allocs, errs, err = db.GetAllAllocations()
		require.NoError(err)
		require.NotNil(allocs)
		require.Len(allocs, 3)
		require.Contains(allocs, alloc1)
		require.Contains(allocs, alloc2)
		require.Contains(allocs, alloc3)
		require.NotNil(errs)
		require.Empty(errs)

		// Deleting a nonexistent alloc is a noop
		require.NoError(db.DeleteAllocationBucket("asdf"))
		allocs, _, err = db.GetAllAllocations()
		require.NoError(err)
		require.NotNil(allocs)
		require.Len(allocs, 3)

		// Delete alloc1
		require.NoError(db.DeleteAllocationBucket(alloc1.ID))
		allocs, errs, err = db.GetAllAllocations()
		require.NoError(err)
		require.NotNil(allocs)
		require.Len(allocs, 2)
		require.Contains(allocs, alloc2)
		require.Contains(allocs, alloc3)
		require.NotNil(errs)
		require.Empty(errs)
	})
}

// The rules come back as they were sent, and "no policy" is told apart from
// "not known". They go with the allocation.
func TestStateDB_NetworkPolicyRules(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		alloc := mock.Alloc()
		must.NoError(t, db.PutAllocation(alloc))
		get := func() *arstate.NetworkPolicyRules {
			rules, err := db.GetNetworkPolicyRules(alloc.ID)
			must.NoError(t, err)
			return rules
		}
		must.Nil(t, get())

		none := &arstate.NetworkPolicyRules{Rules: &structs.NetworkPolicyAllocRules{}, Index: 7,
			NodeAddrs: []netip.Addr{netip.MustParseAddr("10.20.0.1"), netip.MustParseAddr("fd00::1")}}
		must.NoError(t, db.PutNetworkPolicyRules(alloc.ID, none))
		must.Eq(t, none, get())

		// The most that policies of the largest size give: several of them.
		rules := &structs.NetworkPolicyAllocRules{Peers: []*structs.NetworkPolicyPeerAlloc{
			{ID: "a", Namespace: "default", Meta: map[string]string{"app": "web"}, Address: "172.26.64.3"},
		}}
		for i := range 4 {
			peer := &structs.NetworkPolicyPeer{}
			for j := range 16384 {
				peer.CIDR = append(peer.CIDR, fmt.Sprintf("2001:db8:%x:%x:ffff:ffff:ffff:0/112", i, j))
			}
			rules.Policies = append(rules.Policies, &structs.NetworkPolicy{
				Name: fmt.Sprint(i), Namespace: "default", ModifyIndex: 8,
				Ingress: []*structs.NetworkPolicyRule{{Peers: []*structs.NetworkPolicyPeer{peer}, Ports: []string{"443/tcp"}}},
			})
		}
		large := &arstate.NetworkPolicyRules{Rules: rules, Index: 9}
		must.NoError(t, db.PutNetworkPolicyRules(alloc.ID, large))
		must.Eq(t, large, get())

		must.NoError(t, db.DeleteAllocationBucket(alloc.ID))
		must.Nil(t, get())
	})
}

// A damaged entry is an error, not "no policy".
func TestStateDB_NetworkPolicyRules_Damaged(t *testing.T) {
	ci.Parallel(t)

	badger, bolt := setupBadgerStateDB(t), setupBoltStateDB(t)
	putBolt := func(id string, v any) error {
		return bolt.db.Update(func(tx *boltdd.Tx) error {
			bkt, err := getAllocationBucket(tx, id)
			if err != nil {
				return err
			}
			return bkt.Put([]byte("network_policy_rules"), v)
		})
	}
	for name, v := range map[string]any{
		"another type": "x",
		"no rules":     &networkPolicyRulesEntry{},
		"empty policy": &networkPolicyRulesEntry{Rules: &arstate.NetworkPolicyRules{
			Rules: &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{nil}}}},
		"empty peer": &networkPolicyRulesEntry{Rules: &arstate.NetworkPolicyRules{
			Rules: &structs.NetworkPolicyAllocRules{Peers: []*structs.NetworkPolicyPeerAlloc{nil}}}},
	} {
		must.NoError(t, badger.put(allocKeyOf(name, "network_policy_rules"), v))
		must.NoError(t, putBolt(name, v))
		for _, db := range []StateDB{badger, bolt} {
			_, err := db.GetNetworkPolicyRules(name)
			must.Error(t, err, must.Sprint(db.Name(), name))
		}
	}
}

// TestStateDB_Batch asserts the behavior of PutAllocation, PutNetworkStatus and
// DeleteAllocationBucket in batch mode, for all operational StateDB implementations.
func TestStateDB_Batch(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		require := require.New(t)

		// Write 1000 allocations and network statuses in batch mode
		const numAllocs = 1000
		var allocs []*structs.Allocation
		for i := 0; i < numAllocs; i++ {
			allocs = append(allocs, mock.Alloc())
		}
		var wg sync.WaitGroup
		for _, alloc := range allocs {
			wg.Add(1)
			go func(alloc *structs.Allocation) {
				require.NoError(db.PutNetworkStatus(alloc.ID, mock.AllocNetworkStatus(), WithBatchMode()))
				require.NoError(db.PutAllocation(alloc, WithBatchMode()))
				wg.Done()
			}(alloc)
		}
		wg.Wait()

		// Retrieve allocs and make sure they are the same (order can differ)
		readAllocs, errs, err := db.GetAllAllocations()
		require.NoError(err)
		require.NotNil(readAllocs)
		require.Len(readAllocs, len(allocs))
		require.NotNil(errs)
		require.Empty(errs)

		readAllocsById := make(map[string]*structs.Allocation)
		for _, readAlloc := range readAllocs {
			readAllocsById[readAlloc.ID] = readAlloc
		}
		for _, alloc := range allocs {
			readAlloc, ok := readAllocsById[alloc.ID]
			if !ok {
				t.Fatalf("no alloc with ID=%q", alloc.ID)
			}
			if !reflect.DeepEqual(readAlloc, alloc) {
				pretty.Ldiff(t, readAlloc, alloc)
				t.Fatalf("alloc %q unequal", alloc.ID)
			}
		}

		// Delete all allocs in batch mode
		for _, alloc := range allocs {
			wg.Add(1)
			go func(alloc *structs.Allocation) {
				require.NoError(db.DeleteAllocationBucket(alloc.ID, WithBatchMode()))
				wg.Done()
			}(alloc)
		}
		wg.Wait()

		// Check all allocs were deleted.
		readAllocs, errs, err = db.GetAllAllocations()
		require.NoError(err)
		require.Empty(readAllocs)
		require.Empty(errs)
	})
}

// TestStateDB_TaskState asserts the behavior of task state related StateDB
// methods.
func TestStateDB_TaskState(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		require := require.New(t)

		// Getting nonexistent state should return nils
		ls, ts, err := db.GetTaskRunnerState("allocid", "taskname")
		require.NoError(err)
		require.Nil(ls)
		require.Nil(ts)

		// Putting TaskState without first putting the allocation should work
		state := structs.NewTaskState()
		state.Failed = true // set a non-default value
		require.NoError(db.PutTaskState("allocid", "taskname", state))

		// Getting should return the available state
		ls, ts, err = db.GetTaskRunnerState("allocid", "taskname")
		require.NoError(err)
		require.Nil(ls)
		require.Equal(state, ts)

		// Deleting a nonexistent task should not error
		require.NoError(db.DeleteTaskBucket("adsf", "asdf"))
		require.NoError(db.DeleteTaskBucket("asllocid", "asdf"))

		// Data should be untouched
		ls, ts, err = db.GetTaskRunnerState("allocid", "taskname")
		require.NoError(err)
		require.Nil(ls)
		require.Equal(state, ts)

		// Deleting the task should remove the state
		require.NoError(db.DeleteTaskBucket("allocid", "taskname"))
		ls, ts, err = db.GetTaskRunnerState("allocid", "taskname")
		require.NoError(err)
		require.Nil(ls)
		require.Nil(ts)

		// Putting LocalState should work just like TaskState
		origLocalState := trstate.NewLocalState()
		require.NoError(db.PutTaskRunnerLocalState("allocid", "taskname", origLocalState))
		ls, ts, err = db.GetTaskRunnerState("allocid", "taskname")
		require.NoError(err)
		require.Equal(origLocalState, ls)
		require.Nil(ts)
	})
}

// TestStateDB_DeviceManager asserts the behavior of device manager state related StateDB
// methods.
func TestStateDB_DeviceManager(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		require := require.New(t)

		// Getting nonexistent state should return nils
		ps, err := db.GetDevicePluginState()
		require.NoError(err)
		require.Nil(ps)

		// Putting PluginState should work
		state := &dmstate.PluginState{}
		require.NoError(db.PutDevicePluginState(state))

		// Getting should return the available state
		ps, err = db.GetDevicePluginState()
		require.NoError(err)
		require.NotNil(ps)
		require.Equal(state, ps)
	})
}

// TestStateDB_DriverManager asserts the behavior of device manager state related StateDB
// methods.
func TestStateDB_DriverManager(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		require := require.New(t)

		// Getting nonexistent state should return nils
		ps, err := db.GetDriverPluginState()
		require.NoError(err)
		require.Nil(ps)

		// Putting PluginState should work
		state := &driverstate.PluginState{}
		require.NoError(db.PutDriverPluginState(state))

		// Getting should return the available state
		ps, err = db.GetDriverPluginState()
		require.NoError(err)
		require.NotNil(ps)
		require.Equal(state, ps)
	})
}

// TestStateDB_DynamicRegistry asserts the behavior of dynamic registry state related StateDB
// methods.
func TestStateDB_DynamicRegistry(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		require := require.New(t)

		// Getting nonexistent state should return nils
		ps, err := db.GetDynamicPluginRegistryState()
		require.NoError(err)
		require.Nil(ps)

		// Putting PluginState should work
		state := &dynamicplugins.RegistryState{}
		require.NoError(db.PutDynamicPluginRegistryState(state))

		// Getting should return the available state
		ps, err = db.GetDynamicPluginRegistryState()
		require.NoError(err)
		require.NotNil(ps)
		require.Equal(state, ps)
	})
}

func TestStateDB_CheckResult_keyForCheck(t *testing.T) {
	ci.Parallel(t)

	allocID := "alloc1"
	checkID := structs.CheckID("id1")
	result := keyForCheck(allocID, checkID)
	exp := allocID + "_" + string(checkID)
	must.Eq(t, exp, string(result))
}

func TestStateDB_CheckResult(t *testing.T) {
	ci.Parallel(t)

	qr := func(id string) *structs.CheckQueryResult {
		return &structs.CheckQueryResult{
			ID:        structs.CheckID(id),
			Mode:      "healthiness",
			Status:    "passing",
			Output:    "nomad: tcp ok",
			Timestamp: 1,
			Group:     "group",
			Task:      "task",
			Service:   "service",
			Check:     "check",
		}
	}

	testDB(t, func(t *testing.T, db StateDB) {
		t.Run("put and get", func(t *testing.T) {
			err := db.PutCheckResult("alloc1", qr("abc123"))
			must.NoError(t, err)
			results, err := db.GetCheckResults()
			must.NoError(t, err)
			must.MapContainsKeys(t, results, []string{"alloc1"})
			must.MapContainsKeys(t, results["alloc1"], []structs.CheckID{"abc123"})
		})
	})

	testDB(t, func(t *testing.T, db StateDB) {
		t.Run("delete", func(t *testing.T) {
			must.NoError(t, db.PutCheckResult("alloc1", qr("id1")))
			must.NoError(t, db.PutCheckResult("alloc1", qr("id2")))
			must.NoError(t, db.PutCheckResult("alloc1", qr("id3")))
			must.NoError(t, db.PutCheckResult("alloc1", qr("id4")))
			must.NoError(t, db.PutCheckResult("alloc2", qr("id5")))
			err := db.DeleteCheckResults("alloc1", []structs.CheckID{"id2", "id3"})
			must.NoError(t, err)
			results, err := db.GetCheckResults()
			must.NoError(t, err)
			must.MapContainsKeys(t, results, []string{"alloc1", "alloc2"})
			must.MapContainsKeys(t, results["alloc1"], []structs.CheckID{"id1", "id4"})
			must.MapContainsKeys(t, results["alloc2"], []structs.CheckID{"id5"})
		})
	})

	testDB(t, func(t *testing.T, db StateDB) {
		t.Run("purge", func(t *testing.T) {
			must.NoError(t, db.PutCheckResult("alloc1", qr("id1")))
			must.NoError(t, db.PutCheckResult("alloc1", qr("id2")))
			must.NoError(t, db.PutCheckResult("alloc1", qr("id3")))
			must.NoError(t, db.PutCheckResult("alloc1", qr("id4")))
			must.NoError(t, db.PutCheckResult("alloc2", qr("id5")))
			err := db.PurgeCheckResults("alloc1")
			must.NoError(t, err)
			results, err := db.GetCheckResults()
			must.NoError(t, err)
			must.MapContainsKeys(t, results, []string{"alloc2"})
			must.MapContainsKeys(t, results["alloc2"], []structs.CheckID{"id5"})
		})
	})

}

// TestStateDB_ClusterLineage asserts the round trip of the adopted cluster
// lineage and that a fresh database has none.
func TestStateDB_ClusterLineage(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		got, err := db.GetClusterLineage()
		must.NoError(t, err)
		must.Eq(t, "", got)

		must.NoError(t, db.PutClusterLineage("lineage-1"))
		got, err = db.GetClusterLineage()
		must.NoError(t, err)
		must.Eq(t, "lineage-1", got)

		must.NoError(t, db.PutClusterLineage("lineage-2"))
		got, err = db.GetClusterLineage()
		must.NoError(t, err)
		must.Eq(t, "lineage-2", got)
	})
}

// TestStateDB_ResyncPending asserts the round trip of the persisted resync
// intent and that a nil value deletes it.
func TestStateDB_ResyncPending(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		got, err := db.GetResyncPending()
		must.NoError(t, err)
		must.Nil(t, got)

		pending := &cstructs.ResyncPending{
			Lineage:   "lineage-1",
			MarkIndex: 42,
			StartedAt: time.Unix(1700000000, 0).UTC(),
		}
		must.NoError(t, db.PutResyncPending(pending))
		got, err = db.GetResyncPending()
		must.NoError(t, err)
		must.Eq(t, pending, got)

		// Writing the same value again must not break the read.
		must.NoError(t, db.PutResyncPending(pending))

		must.NoError(t, db.PutResyncPending(nil))
		got, err = db.GetResyncPending()
		must.NoError(t, err)
		must.Nil(t, got)

		// Deleting an absent intent is not an error, and a new one can be
		// stored after the delete.
		must.NoError(t, db.PutResyncPending(nil))
		must.NoError(t, db.PutResyncPending(pending))
		got, err = db.GetResyncPending()
		must.NoError(t, err)
		must.Eq(t, pending, got)
	})
}

// TestStateDB_LastResync asserts the round trip of the last completed resync.
func TestStateDB_LastResync(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		got, err := db.GetLastResync()
		must.NoError(t, err)
		must.Nil(t, got)

		last := &cstructs.LastResync{
			Lineage: "lineage-1",
			At:      time.Unix(1700000000, 0).UTC(),
		}
		must.NoError(t, db.PutLastResync(last))
		got, err = db.GetLastResync()
		must.NoError(t, err)
		must.Eq(t, last, got)
	})
}

// TestStateDB_SelfDrain asserts the round trip of the record of the drain on
// shutdown and that a nil value deletes it.
func TestStateDB_SelfDrain(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		got, err := db.GetSelfDrain()
		must.NoError(t, err)
		must.Nil(t, got)

		first := &cstructs.SelfDrain{ID: "drain-1", StartedAt: time.Unix(1700000000, 0).UTC()}
		must.NoError(t, db.PutSelfDrain(first))
		got, err = db.GetSelfDrain()
		must.NoError(t, err)
		must.Eq(t, first, got)

		// A new drain replaces the record.
		second := &cstructs.SelfDrain{ID: "drain-2", StartedAt: time.Unix(1700000100, 0).UTC()}
		must.NoError(t, db.PutSelfDrain(second))
		got, err = db.GetSelfDrain()
		must.NoError(t, err)
		must.Eq(t, second, got)

		must.NoError(t, db.PutSelfDrain(nil))
		got, err = db.GetSelfDrain()
		must.NoError(t, err)
		must.Nil(t, got)

		// Deleting an absent record is not an error, and the same record
		// can be stored again after the delete.
		must.NoError(t, db.PutSelfDrain(nil))
		must.NoError(t, db.PutSelfDrain(second))
		got, err = db.GetSelfDrain()
		must.NoError(t, err)
		must.Eq(t, second, got)
	})
}

// TestStateDB_SelfDrain_NoopAndErr asserts that the no-op database keeps no
// record of the drain on shutdown and the error database fails both ways.
func TestStateDB_SelfDrain_NoopAndErr(t *testing.T) {
	ci.Parallel(t)

	noop := NoopDB{}
	must.NoError(t, noop.PutSelfDrain(&cstructs.SelfDrain{ID: "drain-1"}))
	got, err := noop.GetSelfDrain()
	must.NoError(t, err)
	must.Nil(t, got)

	errDB := &ErrDB{}
	must.Error(t, errDB.PutSelfDrain(&cstructs.SelfDrain{ID: "drain-1"}))
	_, err = errDB.GetSelfDrain()
	must.Error(t, err)
}

func TestStateDB_DynamicUsers(t *testing.T) {
	ci.Parallel(t)
	testDB(t, func(t *testing.T, db StateDB) {
		got, err := db.GetDynamicUsers()
		must.NoError(t, err)
		must.MapEmpty(t, got)

		first := &dynamic.Record{Tasks: map[string]dynamic.UGID{"web": 80_000}}
		must.NoError(t, db.PutDynamicUsers("a", first))
		second := &dynamic.Record{Tasks: map[string]dynamic.UGID{"web": 80_000, "db": 80_002},
			Others: []dynamic.UGID{80_001}, TakenBy: "c", LeftSince: "boot"}
		must.NoError(t, db.PutDynamicUsers("b", first))
		must.NoError(t, db.PutDynamicUsers("b", second))

		// They stay as long as the directory of the allocation, not as its state
		must.NoError(t, db.DeleteAllocationBucket("a"))
		must.NoError(t, db.DeleteAllAllocations())
		got, err = db.GetDynamicUsers()
		must.NoError(t, err)
		must.Eq(t, map[string]*dynamic.Record{"a": first, "b": second}, got)

		must.NoError(t, db.PutDynamicUsers("b", nil))
		must.NoError(t, db.PutDynamicUsers("unknown", nil))
		got, err = db.GetDynamicUsers()
		must.NoError(t, err)
		must.Eq(t, map[string]*dynamic.Record{"a": first}, got)
		must.NoError(t, db.PutDynamicUsers("b", second))
		got, err = db.GetDynamicUsers()
		must.NoError(t, err)
		must.MapLen(t, 2, got)
	})
	must.NoError(t, NoopDB{}.PutDynamicUsers("a", nil))
	must.Error(t, new(ErrDB).PutDynamicUsers("a", nil))
}

// A damaged entry is named, and does not hide the others.
func TestStateDB_DynamicUsers_Damaged(t *testing.T) {
	ci.Parallel(t)
	badgerDB, boltDB := setupBadgerStateDB(t), setupBoltStateDB(t)
	for _, db := range []StateDB{badgerDB, boltDB} {
		for _, allocID := range []string{"a", "b"} {
			must.NoError(t, db.PutDynamicUsers(allocID, &dynamic.Record{Others: []dynamic.UGID{1}}))
		}
	}
	damaged := []byte{0xc1}
	must.NoError(t, badgerDB.db.Update(func(txn *badger.Txn) error { return txn.Set(dynamicUsersKeyOf("a"), damaged) }))
	must.NoError(t, boltDB.DB().BoltDB().Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(dynamicUsersBucket).Put([]byte("a"), damaged)
	}))
	for _, db := range []StateDB{badgerDB, boltDB} {
		got, err := db.GetDynamicUsers()
		must.NoError(t, err)
		must.MapLen(t, 2, got)
		must.Nil(t, got["a"])
		must.Eq(t, []dynamic.UGID{1}, got["b"].Others)
	}
}

// TestStateDB_DeleteAllAllocations asserts that DeleteAllAllocations drops
// the state of every allocation and every check result, and nothing else.
func TestStateDB_DeleteAllAllocations(t *testing.T) {
	ci.Parallel(t)

	qr := func(id string) *structs.CheckQueryResult {
		return &structs.CheckQueryResult{ID: structs.CheckID(id), Mode: "healthiness", Status: "passing"}
	}

	testDB(t, func(t *testing.T, db StateDB) {
		// Two allocations with every kind of per-allocation state.
		allocs := []*structs.Allocation{mock.Alloc(), mock.BatchAlloc()}
		for i, alloc := range allocs {
			must.NoError(t, db.PutAllocation(alloc))
			must.NoError(t, db.PutDeploymentStatus(alloc.ID, alloc.DeploymentID, &structs.AllocDeploymentStatus{Canary: true}))
			must.NoError(t, db.PutNetworkStatus(alloc.ID, mock.AllocNetworkStatus()))
			must.NoError(t, db.PutNetworkPolicyRules(alloc.ID, &arstate.NetworkPolicyRules{Rules: &structs.NetworkPolicyAllocRules{}}))
			must.NoError(t, db.PutAcknowledgedState(alloc.ID, &arstate.State{ClientStatus: "running"}))
			must.NoError(t, db.PutAllocVolumes(alloc.ID, &arstate.AllocVolumes{}))
			ts := structs.NewTaskState()
			ts.Failed = true
			must.NoError(t, db.PutTaskState(alloc.ID, "web", ts))
			must.NoError(t, db.PutTaskRunnerLocalState(alloc.ID, "web", trstate.NewLocalState()))
			must.NoError(t, db.PutCheckResult(alloc.ID, qr("check"+string(rune('a'+i)))))
		}

		// Everything that must survive.
		meta := map[string]*string{"k": new(string)}
		must.NoError(t, db.PutNodeMeta(meta))
		registration := &cstructs.NodeRegistration{HasRegistered: true,
			HeartbeatSent: time.Unix(1700000000, 5).UTC(), HeartbeatTTL: 14 * time.Second}
		must.NoError(t, db.PutNodeRegistration(registration))
		must.NoError(t, db.PutDevicePluginState(&dmstate.PluginState{}))
		must.NoError(t, db.PutDriverPluginState(&driverstate.PluginState{}))
		must.NoError(t, db.PutDynamicPluginRegistryState(&dynamicplugins.RegistryState{}))
		must.NoError(t, db.PutClusterLineage("lineage-1"))
		selfDrain := &cstructs.SelfDrain{ID: "drain-1", StartedAt: time.Unix(1700000000, 0).UTC()}
		must.NoError(t, db.PutSelfDrain(selfDrain))

		must.NoError(t, db.DeleteAllAllocations())

		got, errs, err := db.GetAllAllocations()
		must.NoError(t, err)
		must.SliceEmpty(t, got)
		must.MapEmpty(t, errs)

		results, err := db.GetCheckResults()
		must.NoError(t, err)
		must.MapEmpty(t, results)

		for _, alloc := range allocs {
			ds, err := db.GetDeploymentStatus(alloc.ID, alloc.DeploymentID)
			must.NoError(t, err)
			must.Nil(t, ds)
			ns, err := db.GetNetworkStatus(alloc.ID)
			must.NoError(t, err)
			must.Nil(t, ns)
			rules, err := db.GetNetworkPolicyRules(alloc.ID)
			must.NoError(t, err)
			must.Nil(t, rules)
			as, err := db.GetAcknowledgedState(alloc.ID)
			must.NoError(t, err)
			must.Nil(t, as)
			vols, err := db.GetAllocVolumes(alloc.ID)
			must.NoError(t, err)
			must.Nil(t, vols)
			ls, tstate, err := db.GetTaskRunnerState(alloc.ID, "web")
			must.NoError(t, err)
			must.Nil(t, ls)
			must.Nil(t, tstate)
		}

		gotMeta, err := db.GetNodeMeta()
		must.NoError(t, err)
		must.Eq(t, meta, gotMeta)
		reg, err := db.GetNodeRegistration()
		must.NoError(t, err)
		must.Eq(t, registration, reg)
		dev, err := db.GetDevicePluginState()
		must.NoError(t, err)
		must.NotNil(t, dev)
		drv, err := db.GetDriverPluginState()
		must.NoError(t, err)
		must.NotNil(t, drv)
		dyn, err := db.GetDynamicPluginRegistryState()
		must.NoError(t, err)
		must.NotNil(t, dyn)
		lineage, err := db.GetClusterLineage()
		must.NoError(t, err)
		must.Eq(t, "lineage-1", lineage)
		gotDrain, err := db.GetSelfDrain()
		must.NoError(t, err)
		must.Eq(t, selfDrain, gotDrain)

		// The database is usable afterwards: the same values can be written
		// again (an unchanged-write cache must not swallow them).
		must.NoError(t, db.PutAllocation(allocs[0]))
		must.NoError(t, db.PutCheckResult(allocs[0].ID, qr("checka")))
		got, _, err = db.GetAllAllocations()
		must.NoError(t, err)
		must.Len(t, 1, got)
		results, err = db.GetCheckResults()
		must.NoError(t, err)
		must.MapLen(t, 1, results)

		// Deleting twice is not an error.
		must.NoError(t, db.DeleteAllAllocations())
		must.NoError(t, db.DeleteAllAllocations())
	})
}

// TestStateDB_Upgrade asserts calling Upgrade on new databases always
// succeeds.
func TestStateDB_Upgrade(t *testing.T) {
	ci.Parallel(t)

	testDB(t, func(t *testing.T, db StateDB) {
		require.NoError(t, db.Upgrade())
	})
}
