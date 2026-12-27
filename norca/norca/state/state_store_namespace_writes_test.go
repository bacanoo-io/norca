// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// testNamespaces creates the namespaces at index 1.
func testNamespaces(t testing.TB, s *StateStore, names ...string) {
	t.Helper()
	var namespaces []*structs.Namespace
	for _, name := range names {
		namespaces = append(namespaces, &structs.Namespace{Name: name})
	}
	must.NoError(t, s.UpsertNamespaces(1, namespaces))
}

// The endpoints look for the namespace in a snapshot. A write that is applied after
// the deletion of its namespace must not leave a row there, which nobody sees until
// somebody creates a namespace of that name. What is there can still be changed: a
// controller has to take away its finalizer.
func TestStateStore_WritesIntoDeletedNamespace(t *testing.T) {
	ci.Parallel(t)

	const ns = "gone"
	object := func() *structs.CustomObject { return testCustomObject("db.example.com", "Postgres", ns, "a") }
	for _, tc := range []struct {
		name   string
		write  func(s *StateStore, index uint64) error
		change func(s *StateStore, index uint64) error // of the row that write made
	}{
		{name: "object",
			write: func(s *StateStore, index uint64) error {
				return s.UpsertCustomObject(structs.MsgTypeTestSetup, index, object(), 0)
			},
			change: func(s *StateStore, index uint64) error {
				obj, err := s.CustomObjectByName(nil, "db.example.com", "Postgres", ns, "a")
				must.NoError(t, err)
				changed := obj.Copy()
				changed.Finalizers = nil
				return s.UpsertCustomObject(structs.MsgTypeTestSetup, index, changed, obj.ModifyIndex)
			}},
		{name: "operation of Rigger",
			write: func(s *StateStore, index uint64) error {
				return s.ApplyRiggerOperation(structs.MsgTypeTestSetup, index, &structs.RiggerOperationWriteRequest{
					Record: &structs.RiggerStackRecord{Namespace: ns, Stack: "web", Operation: "one"}})
			}},
		{name: "secret",
			write: func(s *StateStore, index uint64) error {
				return s.ApplySecret(structs.MsgTypeTestSetup, index, &structs.SecretApplyRequest{Secret: testSecretRow(ns, "db")})
			}},
		{name: "secret engine",
			write: func(s *StateStore, index uint64) error {
				engine := testSecretEngine("pg")
				engine.Namespace = ns
				return s.ApplySecretEngine(structs.MsgTypeTestSetup, index, &structs.SecretEngineApplyRequest{Engine: engine})
			}},
		{name: "network policy",
			write: func(s *StateStore, index uint64) error {
				return s.UpsertNetworkPolicies(structs.MsgTypeTestSetup, index, []*structs.NetworkPolicy{{Namespace: ns, Name: "web"}})
			}},
		{name: "intention",
			write: func(s *StateStore, index uint64) error {
				return s.UpsertServiceIntentions(structs.MsgTypeTestSetup, index, []*structs.ServiceIntention{
					{Namespace: ns, Destination: "api", SourceNamespace: "default", Source: "web", Action: structs.ServiceIntentionActionAllow}})
			}},
		{name: "variable",
			write: func(s *StateStore, index uint64) error {
				sv := mock.VariableEncrypted()
				sv.Namespace = ns
				return s.VarSet(index, &structs.VarApplyStateRequest{Op: structs.VarOpSet, Var: sv}).Error
			}},
		{name: "external service",
			write: func(s *StateStore, index uint64) error {
				return s.UpsertServiceRegistrations(structs.MsgTypeTestSetup, index, []*structs.ServiceRegistration{
					{ID: "db", ServiceName: "db", Namespace: ns, Address: "10.0.0.1", External: &structs.ServiceExternal{}}})
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStateStore(t)
			must.NoError(t, s.UpsertObjectKind(structs.MsgTypeTestSetup, 10, testObjectKind("db.example.com", "Postgres", true)))
			before := TestAllRows(t, s)
			must.ErrorContains(t, tc.write(s, 11), `namespace "gone" does not exist`)
			must.Eq(t, before, TestAllRows(t, s))

			must.NoError(t, s.UpsertNamespaces(12, []*structs.Namespace{{Name: ns}}))
			must.NoError(t, tc.write(s, 13))
			if tc.change != nil {
				txn := s.db.WriteTxn(14)
				_, err := txn.DeleteAll(TableNamespaces, indexID, ns)
				must.NoError(t, err)
				must.NoError(t, txn.Commit())
				must.NoError(t, tc.change(s, 15))
			}
		})
	}
}

// The registrations of a node come in one request. An allocation that still stops
// after its job was purged and its namespace deleted does not hold up the others.
func TestStateStore_UpsertServiceRegistrations_AllocOfDeletedNamespace(t *testing.T) {
	ci.Parallel(t)

	s := testStateStore(t)
	services := mock.ServiceRegistrations()
	services[0].Namespace, services[1].Namespace = structs.DefaultNamespace, "gone"
	must.NoError(t, s.UpsertServiceRegistrations(structs.MsgTypeTestSetup, 10, services))

	stored, err := s.GetServiceRegistrationByID(nil, services[0].Namespace, services[0].ID)
	must.NoError(t, err)
	must.NotNil(t, stored)
	stored, err = s.GetServiceRegistrationByID(nil, services[1].Namespace, services[1].ID)
	must.NoError(t, err)
	must.Nil(t, stored)
}
