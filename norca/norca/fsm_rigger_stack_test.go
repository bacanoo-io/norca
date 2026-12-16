// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A write of an operation of Rigger writes the operation and the record of
// its stack in one apply; a conflict of the operation writes neither; a
// snapshot carries the records.
func TestStackRecord_Snapshot(t *testing.T) {
	ci.Parallel(t)

	fsm := testFSM(t)
	must.NoError(t, fsm.State().UpsertObjectKind(structs.MsgTypeTestSetup, 10, &structs.ObjectKind{
		Group: structs.RiggerObjectGroup, Kind: structs.RiggerOperationKind, Namespaced: true, Schema: `{"type": "object"}`,
	}))

	apply := func(req *structs.RiggerOperationWriteRequest) any {
		t.Helper()

		buf, err := structs.Encode(structs.RiggerOperationWriteRequestType, req)
		must.NoError(t, err)

		return fsm.Apply(makeLog(buf))
	}

	op := func(name string) *structs.CustomObject {
		return &structs.CustomObject{
			Group: structs.RiggerObjectGroup, Kind: structs.RiggerOperationKind, Namespace: structs.DefaultNamespace, Name: name,
			Spec: map[string]any{"stack": "shop"},
		}
	}

	shop := &structs.RiggerStackRecord{
		Namespace: structs.DefaultNamespace, Stack: "shop", Succeeded: true, Operation: "shop-1",
		PackageDigest: "sha256:p", ValuesHash: "sha256:v", EvaluationDigest: "sha256:e",
		Releases: []structs.RiggerStackRelease{{Namespace: structs.DefaultNamespace, Name: "db", Revision: 2}},
		Secrets: []structs.RiggerStackSecret{
			{Namespace: structs.DefaultNamespace, Path: "shop/admin", ModifyIndex: 7},
			{Namespace: structs.DefaultNamespace, Path: "rigger/stacks/shop/generated", Generated: true},
		},
	}
	cart := &structs.RiggerStackRecord{Namespace: structs.DefaultNamespace, Stack: "cart", Operation: "cart-1"}

	started := &structs.RiggerStackRecord{Namespace: structs.DefaultNamespace, Stack: "shop", Operation: "shop-1"}
	must.Nil(t, apply(&structs.RiggerOperationWriteRequest{Record: started}))
	must.Nil(t, apply(&structs.RiggerOperationWriteRequest{Object: op("shop-1"), Record: shop}))
	must.Nil(t, apply(&structs.RiggerOperationWriteRequest{Record: cart}))

	// A conflict of the check-and-set of the operation: the record stays.
	stale := shop.Copy()
	stale.Succeeded = false
	resp := apply(&structs.RiggerOperationWriteRequest{Object: op("shop-1"), ExpectedModifyIndex: 999, Record: stale})
	err, ok := resp.(error)
	must.True(t, ok)
	must.True(t, structs.IsObjectConflictError(err))

	// A gone stack: its record is deleted; deleting it again does nothing.
	gone := &structs.RiggerStackRecord{Namespace: structs.DefaultNamespace, Stack: "gone"}
	must.Nil(t, apply(&structs.RiggerOperationWriteRequest{Record: gone}))
	must.Nil(t, apply(&structs.RiggerOperationWriteRequest{Record: gone, DeleteRecord: true}))
	must.Nil(t, apply(&structs.RiggerOperationWriteRequest{Record: gone, DeleteRecord: true}))

	check := func(fsm *nomadFSM) {
		t.Helper()

		got, err := fsm.State().RiggerStackRecord(nil, structs.DefaultNamespace, "shop")
		must.NoError(t, err)
		must.NotNil(t, got)
		must.True(t, got.Succeeded)
		must.Eq(t, "sha256:p", got.PackageDigest)
		must.Eq(t, "sha256:v", got.ValuesHash)
		must.Eq(t, "sha256:e", got.EvaluationDigest)
		must.Eq(t, shop.Releases, got.Releases)
		must.Eq(t, shop.Secrets, got.Secrets)
		must.Positive(t, got.CreateIndex)

		obj, err := fsm.State().CustomObjectByName(nil, structs.RiggerObjectGroup, structs.RiggerOperationKind, structs.DefaultNamespace, "shop-1")
		must.NoError(t, err)
		must.NotNil(t, obj)
		must.Eq(t, got.ModifyIndex, obj.ModifyIndex, must.Sprint("one apply writes both"))

		iter, err := fsm.State().RiggerStackRecords(nil)
		must.NoError(t, err)

		var stacks []string
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			stacks = append(stacks, raw.(*structs.RiggerStackRecord).Stack)
		}

		must.SliceContainsAll(t, []string{"cart", "shop"}, stacks)
	}
	check(fsm)

	// A snapshot carries the records.
	check(testSnapshotRestore(t, fsm))
}
