// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
)

func testObjectKind(group, kind string, namespaced bool) *structs.ObjectKind {
	return &structs.ObjectKind{
		Group:      group,
		Kind:       kind,
		Namespaced: namespaced,
		Schema:     `{"type": "object"}`,
	}
}

func testCustomObject(group, kind, ns, name string) *structs.CustomObject {
	return &structs.CustomObject{
		Group:      group,
		Kind:       kind,
		Namespace:  ns,
		Name:       name,
		Generation: 1,
		Spec:       map[string]any{"replicas": float64(1)},
	}
}

func countObjects(t *testing.T, iter memdb.ResultIterator, err error) []string {
	t.Helper()
	must.NoError(t, err)
	var names []string
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		switch v := raw.(type) {
		case *structs.CustomObject:
			names = append(names, v.Namespace+"/"+v.Name)
		case *structs.ObjectKind:
			names = append(names, v.KindRef())
		}
	}
	return names
}

func TestStateStore_ObjectKinds(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)

	ws := memdb.NewWatchSet()
	k, err := store.ObjectKindByName(ws, "db.example.com", "Postgres")
	must.NoError(t, err)
	must.Nil(t, k)

	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 10, testObjectKind("db.example.com", "Postgres", true)))
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 11, testObjectKind("db.example.com", "PostgresBackup", true)))
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 12, testObjectKind("lb.example.com", "LoadBalancer", false)))
	must.True(t, watchFired(ws))

	k, err = store.ObjectKindByName(nil, "db.example.com", "Postgres")
	must.NoError(t, err)
	must.Eq(t, uint64(10), k.CreateIndex)

	iter, err := store.ObjectKinds(nil, "", SortDefault)
	must.Eq(t, []string{"db.example.com/Postgres", "db.example.com/PostgresBackup", "lb.example.com/LoadBalancer"}, countObjects(t, iter, err))
	iter, err = store.ObjectKinds(nil, "db.", SortReverse)
	must.Eq(t, []string{"db.example.com/PostgresBackup", "db.example.com/Postgres"}, countObjects(t, iter, err))

	// Update keeps the create index.
	kind := testObjectKind("db.example.com", "Postgres", true)
	kind.Description = "updated"
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 13, kind))
	k, err = store.ObjectKindByName(nil, "db.example.com", "Postgres")
	must.NoError(t, err)
	must.Eq(t, uint64(10), k.CreateIndex)
	must.Eq(t, uint64(13), k.ModifyIndex)

	// A kind with objects can't be deleted or change its scope.
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 14, testCustomObject("db.example.com", "Postgres", "default", "a"), 0))
	must.ErrorContains(t, store.DeleteObjectKind(structs.MsgTypeTestSetup, 15, "db.example.com", "Postgres"), "still has objects")
	must.ErrorContains(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 15, testObjectKind("db.example.com", "Postgres", false)), "scope")

	// A kind whose name is a prefix of another kind's has its own objects.
	must.NoError(t, store.DeleteObjectKind(structs.MsgTypeTestSetup, 16, "db.example.com", "PostgresBackup"))
	must.ErrorContains(t, store.DeleteObjectKind(structs.MsgTypeTestSetup, 17, "db.example.com", "PostgresBackup"), "not found")

	idx, err := store.Index(TableObjectKinds)
	must.NoError(t, err)
	must.Eq(t, uint64(16), idx)
}

func TestStateStore_CustomObjects(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)
	testNamespaces(t, store, "prod")

	// The kind must exist.
	must.ErrorContains(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 9, testCustomObject("db.example.com", "Postgres", "default", "a"), 0), "not found")

	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 10, testObjectKind("db.example.com", "Postgres", true)))
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 10, testObjectKind("db.example.com", "PostgresX", true)))

	ws := memdb.NewWatchSet()
	_, err := store.CustomObjectByName(ws, "db.example.com", "Postgres", "default", "a")
	must.NoError(t, err)

	a := testCustomObject("db.example.com", "Postgres", "default", "a")
	a.Labels = map[string]string{"team": "finance"}
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 11, a, 0))
	must.True(t, watchFired(ws))
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 12, testCustomObject("db.example.com", "Postgres", "prod", "a"), 0))
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 13, testCustomObject("db.example.com", "Postgres", "default", "b"), 0))
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 14, testCustomObject("db.example.com", "PostgresX", "default", "c"), 0))

	// Create with an expected index, or a second create, conflicts.
	err = store.UpsertCustomObject(structs.MsgTypeTestSetup, 15, testCustomObject("db.example.com", "Postgres", "default", "new"), 5)
	must.True(t, structs.IsObjectConflictError(err))
	err = store.UpsertCustomObject(structs.MsgTypeTestSetup, 15, testCustomObject("db.example.com", "Postgres", "default", "a"), 0)
	must.True(t, structs.IsObjectConflictError(err))

	// Update with the right index keeps the create index.
	update := testCustomObject("db.example.com", "Postgres", "default", "a")
	update.Generation = 2
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 16, update, 11))
	got, err := store.CustomObjectByName(nil, "db.example.com", "Postgres", "default", "a")
	must.NoError(t, err)
	must.Eq(t, uint64(11), got.CreateIndex)
	must.Eq(t, uint64(16), got.ModifyIndex)
	must.Eq(t, uint64(2), got.Generation)

	// A stale index conflicts.
	err = store.UpsertCustomObject(structs.MsgTypeTestSetup, 17, testCustomObject("db.example.com", "Postgres", "default", "a"), 11)
	must.True(t, structs.IsObjectConflictError(err))

	iter, err := store.CustomObjects(nil, "db.example.com", "Postgres", "default", SortDefault)
	must.Eq(t, []string{"default/a", "default/b"}, countObjects(t, iter, err))
	iter, err = store.CustomObjects(nil, "db.example.com", "Postgres", structs.AllNamespacesSentinel, SortDefault)
	must.Eq(t, []string{"default/a", "default/b", "prod/a"}, countObjects(t, iter, err))
	iter, err = store.CustomObjects(nil, "db.example.com", "PostgresX", structs.AllNamespacesSentinel, SortDefault)
	must.Eq(t, []string{"default/c"}, countObjects(t, iter, err))

	// The update removed the label.
	iter, err = store.CustomObjectsByLabel(nil, "team", "finance", SortDefault)
	must.SliceEmpty(t, countObjects(t, iter, err))
	labeled := testCustomObject("db.example.com", "Postgres", "default", "b")
	labeled.Labels = map[string]string{"team": "finance"}
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 18, labeled, 13))
	iter, err = store.CustomObjectsByLabel(nil, "team", "finance", SortDefault)
	must.Eq(t, []string{"default/b"}, countObjects(t, iter, err))

	iter, err = store.CustomObjectsByNamespace(nil, "prod")
	must.Eq(t, []string{"prod/a"}, countObjects(t, iter, err))

	// Delete: a stale index conflicts, 0 deletes unconditionally.
	err = store.DeleteCustomObject(structs.MsgTypeTestSetup, 19, "db.example.com", "Postgres", "default", "a", 11)
	must.True(t, structs.IsObjectConflictError(err))
	must.NoError(t, store.DeleteCustomObject(structs.MsgTypeTestSetup, 20, "db.example.com", "Postgres", "default", "a", 16))
	must.NoError(t, store.DeleteCustomObject(structs.MsgTypeTestSetup, 21, "db.example.com", "Postgres", "prod", "a", 0))
	must.ErrorContains(t, store.DeleteCustomObject(structs.MsgTypeTestSetup, 22, "db.example.com", "Postgres", "prod", "a", 0), "not found")
	// A removal with an expected index of an object that is gone lost a
	// race with another remover: a conflict, not an error.
	err = store.DeleteCustomObject(structs.MsgTypeTestSetup, 22, "db.example.com", "Postgres", "prod", "a", 12)
	must.True(t, structs.IsObjectConflictError(err), must.Sprintf("%v", err))

	idx, err := store.Index(TableCustomObjects)
	must.NoError(t, err)
	must.Eq(t, uint64(21), idx)
}

func TestStateStore_DeleteNamespaceWithCustomObjects(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)

	ns := mock.Namespace()
	must.NoError(t, store.UpsertNamespaces(10, []*structs.Namespace{ns}))
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 11, testObjectKind("db.example.com", "Postgres", true)))
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 12, testCustomObject("db.example.com", "Postgres", ns.Name, "a"), 0))

	must.ErrorContains(t, store.DeleteNamespaces(13, []string{ns.Name}), "custom object")

	must.NoError(t, store.DeleteCustomObject(structs.MsgTypeTestSetup, 14, "db.example.com", "Postgres", ns.Name, "a", 0))
	must.NoError(t, store.DeleteNamespaces(15, []string{ns.Name}))
}

// The ended operations of Rigger go with their namespace; a running one,
// or any other object, keeps it.
func TestStateStore_DeleteNamespaceWithRiggerOperations(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)

	ns := mock.Namespace()
	must.NoError(t, store.UpsertNamespaces(10, []*structs.Namespace{ns}))
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 11, testObjectKind(structs.RiggerObjectGroup, structs.RiggerOperationKind, true)))
	operation := func(name, phase string) *structs.CustomObject {
		obj := testCustomObject(structs.RiggerObjectGroup, structs.RiggerOperationKind, ns.Name, name)
		obj.Spec = map[string]any{"stack": "tree-ns-apps", "action": "destroy"}
		obj.Status = map[string]any{"phase": phase}
		return obj
	}
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 12, operation("apply-1", "Succeeded"), 0))
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 13, operation("destroy-1", structs.RiggerOperationRunning), 0))

	// A running operation keeps the namespace, and nothing is deleted.
	must.ErrorContains(t, store.DeleteNamespaces(14, []string{ns.Name}), `the running operation "destroy-1" of the stack "tree-ns-apps"`)
	iter, err := store.CustomObjects(nil, structs.RiggerObjectGroup, structs.RiggerOperationKind, ns.Name, SortDefault)
	ops := countObjects(t, iter, err)
	must.Len(t, 2, ops)

	// Another object keeps it too, whatever the operations are.
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 15, operation("destroy-1", "Succeeded"), 13))
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 16, testObjectKind(structs.RiggerObjectGroup, "Release", true)))
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 17, testCustomObject(structs.RiggerObjectGroup, "Release", ns.Name, "tree-apps"), 0))
	must.ErrorContains(t, store.DeleteNamespaces(18, []string{ns.Name}), "custom object")

	// Only ended operations left: they go with the namespace.
	must.NoError(t, store.DeleteCustomObject(structs.MsgTypeTestSetup, 19, structs.RiggerObjectGroup, "Release", ns.Name, "tree-apps", 0))
	must.NoError(t, store.DeleteNamespaces(20, []string{ns.Name}))
	iter, err = store.CustomObjects(nil, structs.RiggerObjectGroup, structs.RiggerOperationKind, ns.Name, SortDefault)
	ops = countObjects(t, iter, err)
	must.Len(t, 0, ops)
	got, err := store.NamespaceByName(nil, ns.Name)
	must.NoError(t, err)
	must.Nil(t, got)
	idx, err := store.Index(TableCustomObjects)
	must.NoError(t, err)
	must.Eq(t, uint64(20), idx)
}

// The operations deleted with their namespace are published as deleted
// custom objects, as any deletion of an object is, so the event stream and
// its exports (OpenTelemetry) see them go.
func TestStateStore_DeleteNamespaceWithRiggerOperationsEvents(t *testing.T) {
	ci.Parallel(t)
	store := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer store.StopEventBroker()

	ns := mock.Namespace()
	must.NoError(t, store.UpsertNamespaces(10, []*structs.Namespace{ns}))
	must.NoError(t, store.UpsertObjectKind(structs.ObjectKindUpsertRequestType, 11, testObjectKind(structs.RiggerObjectGroup, structs.RiggerOperationKind, true)))
	for i, name := range []string{"apply-1", "destroy-1"} {
		obj := testCustomObject(structs.RiggerObjectGroup, structs.RiggerOperationKind, ns.Name, name)
		obj.Spec = map[string]any{"stack": "tree-ns-apps"}
		obj.Status = map[string]any{"phase": "Succeeded"}
		must.NoError(t, store.UpsertCustomObject(structs.CustomObjectUpsertRequestType, uint64(12+i), obj, 0))
	}
	must.NoError(t, store.DeleteNamespaces(20, []string{ns.Name}))

	// The helpers read the namespace default; these events are of ns.
	pub, err := store.EventBroker()
	must.NoError(t, err)
	sub, err := pub.Subscribe(&stream.SubscribeRequest{
		Topics:              map[structs.Topic][]string{structs.TopicCustomObject: {"*"}},
		Namespace:           ns.Name,
		Index:               20,
		StartExactlyAtIndex: true,
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()
	var events []structs.Event
	for deadline := time.Now().Add(time.Second); len(events) < 2 && time.Now().Before(deadline); {
		e, err := sub.NextNoBlock()
		must.NoError(t, err)
		if e == nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		events = append(events, e...)
	}
	must.Len(t, 2, events)
	keys := []string{}
	for _, e := range events {
		must.Eq(t, structs.TopicCustomObject, e.Topic)
		must.Eq(t, structs.TypeCustomObjectDeleted, e.Type)
		must.Eq(t, ns.Name, e.Namespace)
		must.Eq(t, uint64(20), e.Index)
		keys = append(keys, e.Key)
	}
	slices.Sort(keys)
	must.Eq(t, []string{"rigger.norca.io/Operation/apply-1", "rigger.norca.io/Operation/destroy-1"}, keys)
}

func TestStateStore_CustomObjectEvents(t *testing.T) {
	ci.Parallel(t)
	store := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer store.StopEventBroker()

	must.NoError(t, store.UpsertObjectKind(structs.ObjectKindUpsertRequestType, 10, testObjectKind("db.example.com", "Postgres", true)))
	must.NoError(t, store.UpsertCustomObject(structs.CustomObjectUpsertRequestType, 11, testCustomObject("db.example.com", "Postgres", "default", "a"), 0))

	status := testCustomObject("db.example.com", "Postgres", "default", "a")
	status.Status = map[string]any{"observedGeneration": float64(1)}
	must.NoError(t, store.UpsertCustomObject(structs.CustomObjectUpsertRequestType, 12, status, 11))

	spec := status.Copy()
	spec.Spec = map[string]any{"replicas": float64(2)}
	spec.Generation = 2
	must.NoError(t, store.UpsertCustomObject(structs.CustomObjectUpsertRequestType, 13, spec, 12))

	must.NoError(t, store.DeleteCustomObject(structs.CustomObjectDeleteRequestType, 14, "db.example.com", "Postgres", "default", "a", 0))
	must.NoError(t, store.DeleteObjectKind(structs.ObjectKindDeleteRequestType, 15, "db.example.com", "Postgres"))

	events := WaitForEvents(t, store, 10, 6, time.Second)
	must.Len(t, 6, events)
	for _, e := range events {
		must.Eq(t, structs.TopicCustomObject, e.Topic)
		must.Eq(t, []string{"db.example.com/Postgres"}, e.FilterKeys)
	}
	must.Eq(t, structs.TypeObjectKindUpserted, events[0].Type)
	must.Eq(t, "db.example.com/Postgres", events[0].Key)
	must.Eq(t, structs.TypeCustomObjectUpserted, events[1].Type)
	must.Eq(t, "db.example.com/Postgres/a", events[1].Key)
	must.Eq(t, "default", events[1].Namespace)
	must.Eq(t, structs.TypeCustomObjectStatusUpdated, events[2].Type)
	must.Eq(t, structs.TypeCustomObjectUpserted, events[3].Type)
	must.Eq(t, uint64(2), events[3].Payload.(*structs.CustomObjectEvent).Object.Generation)
	must.Eq(t, structs.TypeCustomObjectDeleted, events[4].Type)
	must.Eq(t, structs.TypeObjectKindDeleted, events[5].Type)
}

// The limit of a kind is checked with the write itself: creates that run at the same
// time all read a snapshot from before the others.
func TestStateStore_CustomObjects_Limit(t *testing.T) {
	ci.Parallel(t)

	const group, kindName = "db.example.com", "Postgres"
	store := testStateStore(t)
	testNamespaces(t, store, "prod")
	index := uint64(10)
	next := func() uint64 { index++; return index }
	upsertKind := func(limit int) {
		kind := testObjectKind(group, kindName, true)
		kind.Limits = &structs.ObjectKindLimits{MaxObjectsPerNamespace: limit}
		must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, next(), kind))
	}
	create := func(namespace, name string) error {
		return store.UpsertCustomObject(structs.MsgTypeTestSetup, next(), testCustomObject(group, kindName, namespace, name), 0)
	}
	// Each object and each count, also after a restore.
	requireCounts := func(s *StateStore, want map[string]int) {
		t.Helper()
		for namespace, n := range want {
			got, err := countCustomObjectsTxn(s.db.ReadTxn(), structs.ObjectKindRef(group, kindName), namespace)
			must.NoError(t, err)
			must.Eq(t, n, got)
		}
	}

	upsertKind(2)
	must.NoError(t, create("default", "a"))
	must.NoError(t, create("default", "b"))
	err := create("default", "c")
	must.ErrorContains(t, err, `namespace "default" has 2 objects of db.example.com/Postgres, the limit`)
	must.NoError(t, create("prod", "c"))
	requireCounts(store, map[string]int{"default": 2, "prod": 1, "dev": 0})

	// An object that is there can be changed at the limit.
	a, err := store.CustomObjectByName(nil, group, kindName, "default", "a")
	must.NoError(t, err)
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, next(), a.Copy(), a.ModifyIndex))

	// Below the number that is there, the limit only refuses new ones.
	upsertKind(1)
	must.ErrorContains(t, create("default", "c"), "the limit")
	must.NoError(t, store.DeleteCustomObject(structs.MsgTypeTestSetup, next(), group, kindName, "default", "a", 0))
	must.ErrorContains(t, create("default", "c"), "the limit")
	must.NoError(t, store.DeleteCustomObject(structs.MsgTypeTestSetup, next(), group, kindName, "default", "b", 0))
	requireCounts(store, map[string]int{"default": 0, "prod": 1})
	must.NoError(t, create("default", "c"))

	// A restored store counts what it was given.
	restored := testStateStore(t)
	restore, err := restored.Restore()
	must.NoError(t, err)
	must.NoError(t, restore.CustomObjectRestore(testCustomObject(group, kindName, "default", "a")))
	must.NoError(t, restore.CustomObjectRestore(testCustomObject(group, kindName, "default", "b")))
	must.NoError(t, restore.Commit())
	requireCounts(restored, map[string]int{"default": 2, "prod": 0})
}

// The limit of a cluster-scoped kind is that of all its objects.
func TestStateStore_CustomObjects_LimitOfClusterScopedKind(t *testing.T) {
	ci.Parallel(t)

	store := testStateStore(t)
	kind := testObjectKind("db.example.com", "Class", false)
	kind.Limits = &structs.ObjectKindLimits{MaxObjectsPerNamespace: 1}
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 10, kind))
	create := func(index uint64, name string) error {
		return store.UpsertCustomObject(structs.MsgTypeTestSetup, index, testCustomObject("db.example.com", "Class", "", name), 0)
	}
	must.NoError(t, create(11, "a"))
	must.ErrorContains(t, create(12, "b"), "the cluster has 1 objects of db.example.com/Class, the limit")
	must.NoError(t, store.DeleteCustomObject(structs.MsgTypeTestSetup, 13, "db.example.com", "Class", "", "a", 0))
	must.NoError(t, create(14, "b"))
}

// The operations of Rigger that go with their namespace are not counted in a new one
// of the same name.
func TestStateStore_CustomObjects_CountAfterDeletedNamespace(t *testing.T) {
	ci.Parallel(t)

	store := testStateStore(t)
	testNamespaces(t, store, "prod")
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 10,
		testObjectKind(structs.RiggerObjectGroup, structs.RiggerOperationKind, true)))
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 11,
		testCustomObject(structs.RiggerObjectGroup, structs.RiggerOperationKind, "prod", "one"), 0))
	must.NoError(t, store.DeleteNamespaces(12, []string{"prod"}))

	n, err := countCustomObjectsTxn(store.db.ReadTxn(), structs.RiggerOperationKindRef, "prod")
	must.NoError(t, err)
	must.Zero(t, n)
}

// A create must not cost more with the number of the objects that are there.
func BenchmarkStateStore_UpsertCustomObject_Limit(b *testing.B) {
	for _, n := range []int{100, 100_000} {
		b.Run(fmt.Sprintf("objects=%d", n), func(b *testing.B) {
			store := TestStateStore(b)
			kind := testObjectKind("db.example.com", "Postgres", true)
			must.NoError(b, store.UpsertObjectKind(structs.MsgTypeTestSetup, 1, kind))
			index := uint64(1)
			create := func() {
				index++
				obj := testCustomObject("db.example.com", "Postgres", "default", fmt.Sprintf("o%d", index))
				must.NoError(b, store.UpsertCustomObject(structs.MsgTypeTestSetup, index, obj, 0))
			}
			for range n {
				create()
			}
			limited := kind.Copy()
			limited.Limits = &structs.ObjectKindLimits{MaxObjectsPerNamespace: 10_000_000}
			index++
			must.NoError(b, store.UpsertObjectKind(structs.MsgTypeTestSetup, index, limited))
			for b.Loop() {
				create()
			}
		})
	}
}
