// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// purgeTest is a server with the namespace "team", which has the secret "app/db"
// with two versions.
type purgeTest struct {
	*engineTest
}

func newPurgeTest(t *testing.T) *purgeTest {
	t.Helper()
	pt := &purgeTest{engineTest: newEngineTest(t, nil)}
	pt.namespace()
	for _, value := range []string{"one", "two"} {
		req := secretWriteReq("app/db", pt.root.SecretID, structs.SecretItems{"password": value})
		req.Namespace = "team"
		var resp structs.SecretWriteResponse
		must.NoError(t, pt.s.RPC(structs.SecretUpsertRPCMethod, req, &resp))
	}
	return pt
}

func (pt *purgeTest) namespace() {
	var resp structs.GenericResponse
	must.NoError(pt.t, pt.s.RPC("Namespace.UpsertNamespaces", &structs.NamespaceUpsertRequest{
		Namespaces:   []*structs.Namespace{{Name: "team"}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: pt.root.SecretID}}, &resp))
}

func (pt *purgeTest) remove(token string, purge bool) error {
	var resp structs.GenericResponse
	return pt.s.RPC("Namespace.DeleteNamespaces", &structs.NamespaceDeleteRequest{
		Namespaces: []string{"team"}, PurgeSecrets: purge,
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: token}}, &resp)
}

func (pt *purgeTest) exists() bool {
	ns, err := pt.s.State().NamespaceByName(nil, "team")
	must.NoError(pt.t, err)
	return ns != nil
}

// engineOf creates the engine "pg" in the namespace. Its operator runs in the
// namespace "default".
func (pt *purgeTest) engineOf() *mockOperator {
	op := startMockOperator(pt.t, pt.engineTest, "")
	engine := operatorEngine()
	engine.Namespace = "team"
	engine.Operator.Namespace = structs.DefaultNamespace
	var resp structs.SecretEngineWriteResponse
	must.NoError(pt.t, pt.s.RPC(structs.SecretEngineUpsertRPCMethod, &structs.SecretEngineUpsertRequest{Engine: engine,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "team", AuthToken: pt.root.SecretID}}, &resp))
	return op
}

func (pt *purgeTest) leaseOf(id string, revoked bool) {
	now := time.Now()
	lease := &structs.SecretLease{ID: id, Namespace: "team", Engine: "pg", Role: "worker", BackendRef: "ref-" + id,
		IssueTime: now.UnixNano(), ExpireTime: now.Add(time.Minute).UnixNano(), MaxExpireTime: now.Add(time.Hour).UnixNano()}
	if revoked {
		lease = secretLeaseRevoked(lease, structs.SecretLeaseRevokeOperator, now)
	}
	_, err := pt.s.secretLeaseApply([]*structs.SecretLease{lease})
	must.NoError(pt.t, err)
}

func TestNamespaceEndpoint_DeleteNamespaces_Secrets(t *testing.T) {
	ci.Parallel(t)
	pt := newPurgeTest(t)

	err := pt.remove(pt.root.SecretID, false)
	must.ErrorContains(t, err, `namespace "team" can't be deleted, it still has 1 secret(s)`)
	must.ErrorContains(t, err, "-purge-secrets")
	must.StrNotContains(t, err.Error(), "app/db")
	code, _, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok)
	must.Eq(t, http.StatusConflict, code)
	must.True(t, pt.exists())

	// Who may destroy the secrets may not delete their namespace by it.
	token := mock.CreatePolicyAndToken(t, pt.s.State(), 1001, "team",
		`namespace "team" { capabilities = ["destroy-secret", "write-secret-engine"] }`)
	must.EqError(t, pt.remove(token.SecretID, true), structs.ErrPermissionDenied.Error())
	must.True(t, pt.exists())

	must.NoError(t, pt.remove(pt.root.SecretID, true))
	must.False(t, pt.exists())
	blobs, err := pt.s.State().SecretStoreBlobsByPrefix(nil, "secrets/")
	must.NoError(t, err)
	must.Nil(t, blobs.Next())

	// A later namespace of the name begins without the old secrets.
	pt.namespace()
	q := secretQuery(pt.root.SecretID)
	q.Namespace = "team"
	var read structs.SecretReadResponse
	must.NoError(t, pt.s.RPC(structs.SecretReadRPCMethod, &structs.SecretReadRequest{Path: "app/db", QueryOptions: q}, &read))
	must.Nil(t, read.Secret)
	must.MapEmpty(t, read.Items)
}

// The purge leaves the records that the single deletions leave.
func TestNamespaceEndpoint_DeleteNamespaces_PurgeAudit(t *testing.T) {
	ci.Parallel(t)
	pt := newPurgeTest(t)
	pt.engineOf()
	broker, err := pt.s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{Namespace: "team",
		Topics: map[structs.Topic][]string{structs.TopicSecretAccess: {"*"}}})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	must.NoError(t, pt.remove(pt.root.SecretID, true))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var got []string
	for len(got) < 2 {
		events, err := sub.Next(ctx)
		must.NoError(t, err)
		for _, e := range events.Events {
			rec := e.Payload.(*structs.SecretAccessEvent)
			if rec.Operation != structs.SecretOpDestroy && rec.Operation != structs.SecretOpEngineDelete {
				continue // the writes of the setup
			}
			must.Eq(t, pt.root.AccessorID, rec.Accessor.AccessorID)
			got = append(got, rec.Operation+" "+rec.Path+" "+rec.Result)
		}
	}
	slices.Sort(got)
	must.Eq(t, []string{"destroy app/db ok", "engine-delete " + secretEnginePath("pg") + " ok"}, got)
}

// The credentials of an engine work at their target until they are revoked there, and
// only the engine and its leases know of them.
func TestNamespaceEndpoint_DeleteNamespaces_PurgeLeases(t *testing.T) {
	ci.Parallel(t)
	pt := newPurgeTest(t)
	op := pt.engineOf()
	pt.leaseOf("live", false)

	err := pt.remove(pt.root.SecretID, true)
	must.ErrorContains(t, err, "1 lease(s) of its secret engines are not revoked")
	must.True(t, pt.exists())

	// Revoked, but the operator has not heard of it.
	pt.leaseOf("live", true)
	op.status.Store(http.StatusInternalServerError)
	err = pt.remove(pt.root.SecretID, true)
	must.ErrorContains(t, err, "sending the revocations of its leases")
	must.ErrorContains(t, err, "norca secret engine delete -namespace team -force pg")
	must.True(t, pt.exists())
	must.NotNil(t, pt.lease("live"))

	op.status.Store(http.StatusOK)
	must.NoError(t, pt.remove(pt.root.SecretID, true))
	must.True(t, op.isRevoked("ref-live"))
	must.False(t, pt.exists())
	must.Nil(t, pt.lease("live"))
}
