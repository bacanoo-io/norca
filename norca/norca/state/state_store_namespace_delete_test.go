// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// testNamespaceSecrets writes a secret with two versions, an engine and a revoked
// lease of it into the namespace, at the indexes 20 to 22.
func testNamespaceSecrets(t testing.TB, s *StateStore, ns string) {
	t.Helper()
	must.NoError(t, s.ApplySecret(structs.SecretApplyRequestType, 20, &structs.SecretApplyRequest{
		Secret: testSecretRow(ns, "app/db"),
		Blobs: []*structs.SecretStoreBlob{
			{Path: "secrets/meta/" + ns + "/app/db", Value: []byte("m")},
			{Path: "secrets/data/" + ns + "/app/db/1", Value: []byte("one")},
			{Path: "secrets/data/" + ns + "/app/db/2", Value: []byte("two")},
		},
	}))
	engine := testSecretEngine("pg")
	engine.Namespace = ns
	must.NoError(t, s.ApplySecretEngine(structs.SecretEngineApplyRequestType, 21, &structs.SecretEngineApplyRequest{Engine: engine}))
	must.NoError(t, s.ApplySecretLeases(structs.SecretLeaseApplyRequestType, 22, &structs.SecretLeaseApplyRequest{
		Leases: []*structs.SecretLease{testNamespaceLease("lease-"+ns, ns, true)}}))
}

func testNamespaceLease(id, ns string, revoked bool) *structs.SecretLease {
	lease := testSecretLease(id, "pg")
	lease.Namespace, lease.Revoked = ns, revoked
	return lease
}

// What is in a namespace keeps it, and one error says all of it with its count.
func TestStateStore_DeleteNamespaces_Holds(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name  string
		write func(t *testing.T, s *StateStore, ns string)
		want  string
	}{
		{"job that is not dead", func(t *testing.T, s *StateStore, ns string) {
			job := mock.Job()
			job.Namespace = ns
			must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 20, nil, job))
		}, "1 job(s) that are not dead"},
		{"volume", func(t *testing.T, s *StateStore, ns string) {
			vol := mock.CSIVolume(mock.CSIPlugin())
			vol.Namespace = ns
			must.NoError(t, s.UpsertCSIVolume(20, []*structs.CSIVolume{vol}))
		}, "1 volume(s)"},
		{"variable", func(t *testing.T, s *StateStore, ns string) {
			sv := mock.VariableEncrypted()
			sv.Namespace = ns
			must.NoError(t, s.VarSet(20, &structs.VarApplyStateRequest{Op: structs.VarOpSet, Var: sv}).Error)
		}, "1 variable(s)"},
		{"object", func(t *testing.T, s *StateStore, ns string) {
			must.NoError(t, s.UpsertObjectKind(structs.MsgTypeTestSetup, 19, testObjectKind("db.example.com", "Postgres", true)))
			must.NoError(t, s.UpsertCustomObject(structs.MsgTypeTestSetup, 20, testCustomObject("db.example.com", "Postgres", ns, "a"), 0))
		}, "1 object(s)"},
		{"external service", func(t *testing.T, s *StateStore, ns string) {
			must.NoError(t, s.UpsertServiceRegistrations(structs.MsgTypeTestSetup, 20, []*structs.ServiceRegistration{
				{ID: "db", ServiceName: "db", Namespace: ns, Address: "10.0.0.1", External: &structs.ServiceExternal{}}}))
		}, "1 external service(s)"},
		{"secrets", func(t *testing.T, s *StateStore, ns string) { testNamespaceSecrets(t, s, ns) }, "1 secret(s), 1 secret engine(s)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStateStore(t)
			testNamespaces(t, s, "team", "empty")
			tc.write(t, s, "team")
			before := TestAllRows(t, s)

			err := s.DeleteNamespaces(30, []string{"empty", "team"})
			must.ErrorContains(t, err, `namespace "team" can't be deleted, it still has `+tc.want)
			code, _, ok := structs.CodeFromRPCCodedErr(err)
			must.True(t, ok)
			must.Eq(t, http.StatusConflict, code)
			must.StrNotContains(t, err.Error(), "app/db") // the name of a secret is not told
			must.Eq(t, before, TestAllRows(t, s))
		})
	}

	t.Run("several kinds", func(t *testing.T) {
		s := testStateStore(t)
		testNamespaces(t, s, "team", "other")
		sv := mock.VariableEncrypted()
		sv.Namespace = "team"
		must.NoError(t, s.VarSet(19, &structs.VarApplyStateRequest{Op: structs.VarOpSet, Var: sv}).Error)
		testNamespaceSecrets(t, s, "team")
		must.NoError(t, s.ApplySecret(structs.MsgTypeTestSetup, 23, &structs.SecretApplyRequest{Secret: testSecretRow("other", "x")}))
		err := s.DeleteNamespaces(30, []string{"team", "other"})
		must.ErrorContains(t, err, `namespace "team" can't be deleted, it still has 1 variable(s), 1 secret(s), 1 secret engine(s)`)
		must.ErrorContains(t, err, `namespace "other" can't be deleted, it still has 1 secret(s)`)
		must.ErrorContains(t, err, "-purge-secrets")
	})
}

// The rules of who may call and who may reach the services of a namespace mean nothing
// without it, and must not hold for a later namespace of the same name.
func TestStateStore_DeleteNamespaces_Policies(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()
	testNamespaces(t, s, "team", "team-b")

	intention := func(ns, destination string) *structs.ServiceIntention {
		return &structs.ServiceIntention{Namespace: ns, Destination: destination,
			SourceNamespace: "team", Source: "web", Action: structs.ServiceIntentionActionAllow}
	}
	must.NoError(t, s.UpsertServiceIntentions(structs.ServiceIntentionUpsertRequestType, 10, []*structs.ServiceIntention{
		intention("team", "api"), intention("team", "db"), intention("team-b", "api")}))
	must.NoError(t, s.UpsertNetworkPolicies(structs.NetworkPolicyUpsertRequestType, 11, []*structs.NetworkPolicy{
		{Namespace: "team", Name: "web"}, {Namespace: "team-b", Name: "web"}}))

	must.NoError(t, s.DeleteNamespaces(30, []string{"team"}))

	rows := TestAllRows(t, s)
	must.Len(t, 1, rows[TableServiceIntentions])
	must.Eq(t, "team-b", rows[TableServiceIntentions][0].(*structs.ServiceIntention).Namespace)
	must.Len(t, 1, rows[TableNetworkPolicies])
	must.Eq(t, "team-b", rows[TableNetworkPolicies][0].(*structs.NetworkPolicy).Namespace)
	for _, table := range []string{TableServiceIntentions, TableNetworkPolicies, TableNamespaces} {
		index, err := s.Index(table)
		must.NoError(t, err)
		must.Eq(t, 30, index, must.Sprint(table))
	}
	must.MapEq(t, map[string]int{
		"ServiceIntention/" + structs.TypeServiceIntentionDeleted: 2,
		"NetworkPolicy/" + structs.TypeNetworkPolicyDeleted:       1,
		"Namespace/" + structs.TypeNamespaceDeleted:               1,
	}, namespaceDeletionEvents(t, s, "team", 30))
}

// namespaceDeletionEvents counts the events of the index by topic and type.
func namespaceDeletionEvents(t *testing.T, s *StateStore, ns string, index uint64) map[string]int {
	t.Helper()
	got := map[string]int{}
	for _, e := range eventsAt(eventsFrom(t, s, ns, index, 1), index) {
		must.Eq(t, ns, e.Namespace)
		got[fmt.Sprintf("%s/%s", e.Topic, e.Type)]++
	}
	return got
}

// With the consent the secrets and the engines go in the same step, and nothing of
// them is left for a later namespace of the same name.
func TestStateStore_ApplyNamespaceDelete_PurgeSecrets(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()
	testNamespaces(t, s, "team", "team-b")
	testNamespaceSecrets(t, s, "team")
	must.NoError(t, s.ApplySecret(structs.MsgTypeTestSetup, 23, &structs.SecretApplyRequest{Secret: testSecretRow("team-b", "app/db"),
		Blobs: []*structs.SecretStoreBlob{{Path: "secrets/meta/team-b/app/db", Value: []byte("m")}}}))

	must.NoError(t, s.ApplyNamespaceDelete(30, &structs.NamespaceDeleteRequest{
		Namespaces: []string{"team"}, PurgeSecrets: true, LeasesIndex: 25}))

	rows := TestAllRows(t, s)
	must.Len(t, 1, rows[TableSecrets])
	must.Len(t, 1, rows[TableSecretStoreBlobs])
	must.Eq(t, "secrets/meta/team-b/app/db", rows[TableSecretStoreBlobs][0].(*structs.SecretStoreBlob).Path)
	must.Len(t, 0, rows[TableSecretEngines])
	must.Len(t, 0, rows[TableSecretLeases])
	for _, table := range []string{TableSecrets, TableSecretStoreBlobs, TableSecretEngines, TableSecretLeases} {
		index, err := s.Index(table)
		must.NoError(t, err)
		must.Eq(t, 30, index, must.Sprint(table))
	}
	must.MapEq(t, map[string]int{
		"Secret/" + structs.TypeSecretDeleted:       1,
		"Secret/" + structs.TypeSecretEngineDeleted: 1,
		"Secret/" + structs.TypeSecretLeaseDeleted:  1,
		"Namespace/" + structs.TypeNamespaceDeleted: 1,
	}, namespaceDeletionEvents(t, s, "team", 30))
}

func TestStateStore_ApplyNamespaceDelete_PurgeSecretsRefused(t *testing.T) {
	ci.Parallel(t)

	purge := &structs.NamespaceDeleteRequest{Namespaces: []string{"team"}, PurgeSecrets: true, LeasesIndex: 25}

	// The credential of the lease works until it is revoked, and only the engine can do it.
	t.Run("lease that is not revoked", func(t *testing.T) {
		s := testStateStore(t)
		testNamespaces(t, s, "team")
		testNamespaceSecrets(t, s, "team")
		must.NoError(t, s.ApplySecretLeases(structs.MsgTypeTestSetup, 24, &structs.SecretLeaseApplyRequest{
			Leases: []*structs.SecretLease{testNamespaceLease("live-1", "team", false), testNamespaceLease("live-2", "team", false)}}))
		before := TestAllRows(t, s)
		err := s.ApplyNamespaceDelete(30, purge)
		must.ErrorContains(t, err, "2 lease(s) of its secret engines are not revoked")
		must.ErrorContains(t, err, "norca secret lease revoke -namespace team -engine")
		must.Eq(t, before, TestAllRows(t, s))
	})

	// The leader has not sent this revocation to the backend, and the lease is its only record.
	t.Run("lease that changed since the leader looked", func(t *testing.T) {
		s := testStateStore(t)
		testNamespaces(t, s, "team")
		testNamespaceSecrets(t, s, "team")
		must.NoError(t, s.ApplySecretLeases(structs.MsgTypeTestSetup, 26, &structs.SecretLeaseApplyRequest{
			Leases: []*structs.SecretLease{testNamespaceLease("late", "team", true)}}))
		before := TestAllRows(t, s)
		must.ErrorIs(t, s.ApplyNamespaceDelete(30, purge), structs.ErrSecretEngineLeasesChanged)
		must.Eq(t, before, TestAllRows(t, s))
	})

	// The consent is for the secrets only.
	t.Run("variable", func(t *testing.T) {
		s := testStateStore(t)
		testNamespaces(t, s, "team")
		testNamespaceSecrets(t, s, "team")
		sv := mock.VariableEncrypted()
		sv.Namespace = "team"
		must.NoError(t, s.VarSet(24, &structs.VarApplyStateRequest{Op: structs.VarOpSet, Var: sv}).Error)
		before := TestAllRows(t, s)
		err := s.ApplyNamespaceDelete(30, purge)
		must.ErrorContains(t, err, "it still has 1 variable(s)")
		must.StrNotContains(t, err.Error(), "secret(s)")
		must.Eq(t, before, TestAllRows(t, s))
	})
}
