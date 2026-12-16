// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The records of the stacks of a namespace go with it, and are events of
// the topic RiggerStack: written, then deleted.
func TestStateStore_RiggerStackRecordsOfDeletedNamespace(t *testing.T) {
	ci.Parallel(t)

	store := testStateStore(t)

	ns := mock.Namespace()
	must.NoError(t, store.UpsertNamespaces(10, []*structs.Namespace{ns}))

	for i, stack := range []string{"shop", "cart"} {
		must.NoError(t, store.ApplyRiggerOperation(structs.RiggerOperationWriteRequestType, uint64(11+i), &structs.RiggerOperationWriteRequest{
			Record: &structs.RiggerStackRecord{Namespace: ns.Name, Stack: stack},
		}))
	}

	must.NoError(t, store.ApplyRiggerOperation(structs.RiggerOperationWriteRequestType, 13, &structs.RiggerOperationWriteRequest{
		Record: &structs.RiggerStackRecord{Namespace: structs.DefaultNamespace, Stack: "shop"},
	}))

	rec, err := store.RiggerStackRecord(nil, ns.Name, "shop")
	must.NoError(t, err)
	must.NotNil(t, rec)
	must.Eq(t, uint64(11), rec.CreateIndex)

	must.NoError(t, store.DeleteNamespaces(14, []string{ns.Name}))

	for _, stack := range []string{"shop", "cart"} {
		rec, err := store.RiggerStackRecord(nil, ns.Name, stack)
		must.NoError(t, err)
		must.Nil(t, rec)
	}

	rec, err = store.RiggerStackRecord(nil, structs.DefaultNamespace, "shop")
	must.NoError(t, err)
	must.NotNil(t, rec, must.Sprint("the records of other namespaces stay"))

	index, err := store.Index(TableRiggerStackRecords)
	must.NoError(t, err)
	must.Eq(t, uint64(14), index)
}

// A write of a record is an event of the topic RiggerStack in the
// namespace of the stack, keyed by the stack; a deletion too. The write of
// the operation with it is the event of the object, as any write of one.
func TestStateStore_RiggerStackRecordEvents(t *testing.T) {
	ci.Parallel(t)

	store := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer store.StopEventBroker()

	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 9,
		testObjectKind(structs.RiggerObjectGroup, structs.RiggerOperationKind, true)))

	rec := &structs.RiggerStackRecord{Namespace: structs.DefaultNamespace, Stack: "shop", Operation: "shop-1"}
	op := testCustomObject(structs.RiggerObjectGroup, structs.RiggerOperationKind, structs.DefaultNamespace, "shop-1")

	must.NoError(t, store.ApplyRiggerOperation(structs.RiggerOperationWriteRequestType, 10, &structs.RiggerOperationWriteRequest{
		Object: op, Record: rec,
	}))
	must.NoError(t, store.ApplyRiggerOperation(structs.RiggerOperationWriteRequestType, 11, &structs.RiggerOperationWriteRequest{
		Record: rec, DeleteRecord: true,
	}))

	events := WaitForEvents(t, store, 10, 3, 10*time.Second)
	must.Len(t, 3, events)

	must.Eq(t, structs.TopicCustomObject, events[0].Topic)
	must.Eq(t, structs.TypeCustomObjectUpserted, events[0].Type)

	for i, eventType := range []string{structs.TypeRiggerStackRecorded, structs.TypeRiggerStackRecordDeleted} {
		e := events[i+1]
		must.Eq(t, structs.TopicRiggerStack, e.Topic)
		must.Eq(t, eventType, e.Type)
		must.Eq(t, "shop", e.Key)
		must.Eq(t, structs.DefaultNamespace, e.Namespace)

		payload, ok := e.Payload.(*structs.RiggerStackEvent)
		must.True(t, ok)
		must.Eq(t, "shop-1", payload.Record.Operation)
	}
}

// A record of a full apply is written only over the record its own
// operation wrote as it started: not over none, not over that of another
// operation (one a new leader started after it marked this one
// interrupted), not over a full one (the end written twice).
func TestStateStore_RiggerStackRecordOfAFullApply(t *testing.T) {
	ci.Parallel(t)

	store := testStateStore(t)
	index := uint64(10)

	write := func(operation string, succeeded bool) {
		t.Helper()

		index++
		must.NoError(t, store.ApplyRiggerOperation(structs.RiggerOperationWriteRequestType, index, &structs.RiggerOperationWriteRequest{
			Record: &structs.RiggerStackRecord{
				Namespace: structs.DefaultNamespace, Stack: "shop", Operation: operation, Succeeded: succeeded, ValuesHash: operation,
			},
		}))
	}

	record := func() *structs.RiggerStackRecord {
		t.Helper()

		rec, err := store.RiggerStackRecord(nil, structs.DefaultNamespace, "shop")
		must.NoError(t, err)

		return rec
	}

	write("op-1", true)
	must.Nil(t, record(), must.Sprint("a full apply without its start"))

	write("op-1", false)
	write("op-2", false)
	write("op-1", true)
	must.Eq(t, "op-2", record().Operation, must.Sprint("the end of an apply after another started"))
	must.False(t, record().Succeeded)

	write("op-2", true)
	must.True(t, record().Succeeded)
	must.Eq(t, "op-2", record().ValuesHash)
	written := record().ModifyIndex

	write("op-2", true)
	must.Eq(t, written, record().ModifyIndex, must.Sprint("the end of an apply written twice"))

	// A record that did not succeed is written over any.
	write("op-3", false)
	must.Eq(t, "op-3", record().Operation)
}

// The end of an operation changes the record only while it is none or the
// operation's: the operator's mark of an older operation as interrupted,
// or its late end, leaves the record of the operation a new leader started
// since, whose end is then written. A start is written over any record.
func TestStateStore_RiggerStackRecordAtEnd(t *testing.T) {
	ci.Parallel(t)

	store := testStateStore(t)
	index := uint64(10)

	write := func(operation string, succeeded, remove, atEnd bool) {
		t.Helper()

		index++
		must.NoError(t, store.ApplyRiggerOperation(structs.RiggerOperationWriteRequestType, index, &structs.RiggerOperationWriteRequest{
			Record:       &structs.RiggerStackRecord{Namespace: structs.DefaultNamespace, Stack: "shop", Operation: operation, Succeeded: succeeded},
			DeleteRecord: remove, RecordAtEnd: atEnd,
		}))
	}

	record := func() *structs.RiggerStackRecord {
		t.Helper()

		rec, err := store.RiggerStackRecord(nil, structs.DefaultNamespace, "shop")
		must.NoError(t, err)

		return rec
	}

	write("op-a", false, false, false)
	write("op-b", false, false, false)

	write("op-a", false, false, true)
	must.Eq(t, "op-b", record().Operation, must.Sprint("the end of an older operation"))

	write("op-a", false, true, true)
	must.NotNil(t, record(), must.Sprint("the end of an older destroy"))

	write("op-b", true, false, true)
	must.Eq(t, "op-b", record().Operation)
	must.True(t, record().Succeeded, must.Sprint("the end of the newer operation"))

	write("op-b", false, false, true)
	must.False(t, record().Succeeded, must.Sprint("the end of the operation of the record"))

	write("op-c", false, true, false)
	must.Nil(t, record(), must.Sprint("the start of a destroy"))

	write("op-b", false, false, true)
	must.Nil(t, record(), must.Sprint("the end of an operation after a destroy started"))

	write("op-b", true, false, true)
	must.Nil(t, record(), must.Sprint("the full end of an operation after a destroy started"))
}
