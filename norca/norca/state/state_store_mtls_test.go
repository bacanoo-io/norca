// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	memdb "github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
)

func TestStateStore_MTLSRoots(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)

	r1 := &structs.MTLSRoot{ID: "r1", Region: "global", Active: true, SigningKeyID: "key1", SigningKey: []byte("x")}
	r2 := &structs.MTLSRoot{ID: "r2", Region: "other"}
	must.NoError(t, store.UpsertMTLSRoots(structs.MsgTypeTestSetup, 10, []*structs.MTLSRoot{r1, r2}, nil))

	roots, err := store.MTLSRoots(nil)
	must.NoError(t, err)
	must.Len(t, 2, roots)
	got, err := store.MTLSRootByID(nil, "r1")
	must.NoError(t, err)
	must.Eq(t, uint64(10), got.CreateIndex)

	// The root key that encrypts a CA key is in use.
	inUse, err := store.IsRootKeyMetaInUse("key1")
	must.NoError(t, err)
	must.True(t, inUse)
	inUse, err = store.IsRootKeyMetaInUse("key2")
	must.NoError(t, err)
	must.False(t, inUse)

	// Upsert and delete in one transaction.
	ws := memdb.NewWatchSet()
	_, err = store.MTLSRoots(ws)
	must.NoError(t, err)
	r1b := r1.Copy()
	r1b.SigningKeyID = "key2"
	must.NoError(t, store.UpsertMTLSRoots(structs.MsgTypeTestSetup, 11, []*structs.MTLSRoot{r1b}, []string{"r2", "missing"}))
	must.True(t, watchFired(ws))
	roots, err = store.MTLSRoots(nil)
	must.NoError(t, err)
	must.Len(t, 1, roots)
	must.Eq(t, uint64(10), roots[0].CreateIndex)
	must.Eq(t, uint64(11), roots[0].ModifyIndex)
	inUse, err = store.IsRootKeyMetaInUse("key1")
	must.NoError(t, err)
	must.False(t, inUse)
	index, err := store.Index(TableMTLSRoots)
	must.NoError(t, err)
	must.Eq(t, uint64(11), index)
}

func TestStateStore_ServiceIntentions(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)
	testNamespaces(t, store, "prod")

	a := &structs.ServiceIntention{Namespace: "default", Destination: "api", SourceNamespace: "default", Source: "web", Action: "allow"}
	b := &structs.ServiceIntention{Namespace: "default", Destination: "api", SourceNamespace: "*", Source: "*", Action: "deny"}
	c := &structs.ServiceIntention{Namespace: "prod", Destination: "db", SourceNamespace: "prod", Source: "api", Action: "allow"}
	must.NoError(t, store.UpsertServiceIntentions(structs.MsgTypeTestSetup, 10, []*structs.ServiceIntention{a, b, c}))

	list, err := store.ServiceIntentions(nil, "default")
	must.NoError(t, err)
	must.Len(t, 2, list)
	list, err = store.ServiceIntentions(nil, structs.AllNamespacesSentinel)
	must.NoError(t, err)
	must.Len(t, 3, list)

	// Same key replaces.
	a2 := a.Copy()
	a2.Action = "deny"
	must.NoError(t, store.UpsertServiceIntentions(structs.MsgTypeTestSetup, 11, []*structs.ServiceIntention{a2}))
	got, err := store.ServiceIntentionByKey(nil, "default", "api", "default", "web")
	must.NoError(t, err)
	must.Eq(t, "deny", got.Action)
	must.Eq(t, uint64(10), got.CreateIndex)
	must.Eq(t, uint64(11), got.ModifyIndex)

	must.NoError(t, store.DeleteServiceIntentions(structs.MsgTypeTestSetup, 12, []*structs.ServiceIntention{a, c}))
	list, err = store.ServiceIntentions(nil, structs.AllNamespacesSentinel)
	must.NoError(t, err)
	must.Len(t, 1, list)
	must.Eq(t, "*", list[0].Source)
}

func TestEventsFromChanges_ServiceIntention(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	intention := &structs.ServiceIntention{Namespace: "prod", Destination: "api", SourceNamespace: "prod", Source: "web", Action: "allow"}
	out := eventsFromChanges(s.db.ReadTxn(), Changes{
		Index:   100,
		MsgType: structs.ServiceIntentionUpsertRequestType,
		Changes: memdb.Changes{{Table: TableServiceIntentions, After: intention}},
	})
	must.NotNil(t, out)
	must.Len(t, 1, out.Events)
	e := out.Events[0]
	must.Eq(t, structs.TopicServiceIntention, e.Topic)
	must.Eq(t, structs.TypeServiceIntentionUpserted, e.Type)
	must.Eq(t, "api", e.Key)
	must.Eq(t, "prod", e.Namespace)
	must.Eq(t, []string{"web"}, e.FilterKeys)

	out = eventsFromChanges(s.db.ReadTxn(), Changes{
		Index:   101,
		MsgType: structs.ServiceIntentionDeleteRequestType,
		Changes: memdb.Changes{{Table: TableServiceIntentions, Before: intention}},
	})
	must.Len(t, 1, out.Events)
	must.Eq(t, structs.TypeServiceIntentionDeleted, out.Events[0].Type)

	// Trust bundle changes are published, without the key of a root.
	out = eventsFromChanges(s.db.ReadTxn(), Changes{
		Index:   102,
		MsgType: structs.MTLSRootsUpsertRequestType,
		Changes: memdb.Changes{
			{Table: TableMTLSRoots, After: &structs.MTLSRoot{ID: "r", Region: "global", SigningKey: []byte("k"), SigningKeyID: "key1"}},
			{Table: TableMTLSRoots, Before: &structs.MTLSRoot{ID: "old", Region: "global"}},
		},
	})
	must.Len(t, 2, out.Events)
	must.Eq(t, structs.TopicMTLSRoot, out.Events[0].Topic)
	must.Eq(t, structs.TypeMTLSRootUpserted, out.Events[0].Type)
	must.Eq(t, "r", out.Events[0].Key)
	payload := out.Events[0].Payload.(*structs.MTLSRootEvent)
	must.Nil(t, payload.Root.SigningKey)
	must.Eq(t, "", payload.Root.SigningKeyID)
	must.Eq(t, structs.TypeMTLSRootDeleted, out.Events[1].Type)
	must.Eq(t, "old", out.Events[1].Key)
}

// TestStateStore_MTLSRootEvents checks that a subscription to the MTLSRoot
// topic sees the preparation of the next CA and its activation, and that no
// event carries the encrypted key of a CA.
func TestStateStore_MTLSRootEvents(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	now := time.Now().UTC()
	active := &structs.MTLSRoot{ID: "r1", Region: "global", Active: true,
		SigningKey: []byte("secret-key-1"), SigningKeyID: "key-id-1"}
	must.NoError(t, s.UpsertMTLSRoots(structs.MTLSRootsUpsertRequestType, 100, []*structs.MTLSRoot{active}, nil))

	// prepare: a second root with its key, not active
	prepared := &structs.MTLSRoot{ID: "r2", Region: "global", PreparedAt: now,
		SigningKey: []byte("secret-key-2"), SigningKeyID: "key-id-2"}
	must.NoError(t, s.UpsertMTLSRoots(structs.MTLSRootsUpsertRequestType, 101, []*structs.MTLSRoot{prepared}, nil))

	// activate: the prepared root signs, the old one retires without its key
	activated := prepared.Copy()
	activated.Active = true
	retired := active.Copy()
	retired.Active, retired.SigningKey, retired.SigningKeyID, retired.RotatedOutAt = false, nil, "", now
	must.NoError(t, s.UpsertMTLSRoots(structs.MTLSRootsUpsertRequestType, 102, []*structs.MTLSRoot{activated, retired}, nil))

	events := eventsFrom(t, s, "*", 101, 3)
	prepare := eventsAt(events, 101)
	must.Len(t, 1, prepare)
	must.Eq(t, structs.TopicMTLSRoot, prepare[0].Topic)
	must.Eq(t, structs.TypeMTLSRootUpserted, prepare[0].Type)
	root := prepare[0].Payload.(*structs.MTLSRootEvent).Root
	must.Eq(t, "r2", root.ID)
	must.True(t, root.IsPrepared())

	activate := eventsAt(events, 102)
	must.Len(t, 2, activate)
	byID := map[string]*structs.MTLSRoot{}
	for _, e := range activate {
		must.Eq(t, structs.TopicMTLSRoot, e.Topic)
		byID[e.Key] = e.Payload.(*structs.MTLSRootEvent).Root
	}
	must.True(t, byID["r2"].Active)
	must.Eq(t, now, byID["r2"].PreparedAt)
	must.False(t, byID["r1"].Active)
	must.False(t, byID["r1"].RotatedOutAt.IsZero())

	for _, e := range events {
		mustNotContain(t, e, "secret-key", "key-id", base64.StdEncoding.EncodeToString([]byte("secret-key-2")))
	}
}

// TestStateStore_MTLSLinkCA checks the one row of the link CA: a write must
// name the index of the row it read (0 for none), the row keeps its create
// index, and the keyring root key that encrypts its keys counts as in use.
func TestStateStore_MTLSLinkCA(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)

	got, err := store.MTLSLinkCA(nil)
	must.NoError(t, err)
	must.Nil(t, got)

	pending := &structs.MTLSLinkCA{TrustDomain: "global.link", PendingCSR: "csr-1",
		PendingKey: []byte("encrypted-1"), KeyID: "key-1"}
	must.NoError(t, store.UpsertMTLSLinkCA(structs.MTLSLinkCAUpsertRequestType, 10, pending, 0))
	got, err = store.MTLSLinkCA(nil)
	must.NoError(t, err)
	must.Eq(t, "csr-1", got.PendingCSR)
	must.Eq(t, uint64(10), got.CreateIndex)
	must.Eq(t, uint64(10), got.ModifyIndex)
	index, err := store.Index(TableMTLSLinkCA)
	must.NoError(t, err)
	must.Eq(t, uint64(10), index)

	// A write that read no row, or an older one, is refused: the row
	// changed since.
	err = store.UpsertMTLSLinkCA(structs.MTLSLinkCAUpsertRequestType, 11, pending, 0)
	must.ErrorIs(t, err, structs.ErrMTLSLinkCAChanged)
	err = store.UpsertMTLSLinkCA(structs.MTLSLinkCAInstallRequestType, 11, pending, 9)
	must.ErrorIs(t, err, structs.ErrMTLSLinkCAChanged)

	installed := got.Copy()
	installed.PendingCSR, installed.PendingKey = "", nil
	installed.CertPEM, installed.SigningKey = "cert", []byte("encrypted-1")
	must.NoError(t, store.UpsertMTLSLinkCA(structs.MTLSLinkCAInstallRequestType, 12, installed, 10))
	got, err = store.MTLSLinkCA(nil)
	must.NoError(t, err)
	must.Eq(t, "cert", got.CertPEM)
	must.Eq(t, uint64(10), got.CreateIndex)
	must.Eq(t, uint64(12), got.ModifyIndex)

	// The root key that encrypts the keys of the link CA is in use.
	uses, err := store.RootKeyMetaUses("key-1")
	must.NoError(t, err)
	must.Eq(t, 1, uses.MTLSLinkCA)
	must.True(t, uses.InUse())
	inUse, err := store.IsRootKeyMetaInUse("key-1")
	must.NoError(t, err)
	must.True(t, inUse)
	inUse, err = store.IsRootKeyMetaInUse("key-2")
	must.NoError(t, err)
	must.False(t, inUse)
}

// TestStateStore_MTLSLinkCAEvents checks the events of the link CA: a
// request, an install, a re-encryption of the keys and a change of the next
// or the previous link root each publish one event of their type on the
// MTLSLinkCA topic, and no event carries a key.
func TestStateStore_MTLSLinkCAEvents(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	pending := &structs.MTLSLinkCA{TrustDomain: "global.link", PendingCSR: "csr-1",
		PendingKey: []byte("secret-key-1"), KeyID: "key-id-1"}
	must.NoError(t, s.UpsertMTLSLinkCA(structs.MTLSLinkCAUpsertRequestType, 100, pending, 0))

	installed := pending.Copy()
	installed.PendingCSR, installed.PendingKey = "", nil
	installed.CertPEM, installed.SigningKey = "cert-1", []byte("secret-key-1")
	must.NoError(t, s.UpsertMTLSLinkCA(structs.MTLSLinkCAInstallRequestType, 101, installed, 100))

	rewrapped := installed.Copy()
	rewrapped.SigningKey, rewrapped.KeyID = []byte("secret-key-2"), "key-id-2"
	must.NoError(t, s.UpsertMTLSLinkCA(structs.MTLSLinkCAUpsertRequestType, 102, rewrapped, 101))

	renewal := rewrapped.Copy()
	renewal.PendingCSR, renewal.PendingKey = "csr-2", []byte("secret-key-3")
	must.NoError(t, s.UpsertMTLSLinkCA(structs.MTLSLinkCAUpsertRequestType, 103, renewal, 102))

	trusted := renewal.Copy()
	trusted.NextRootPEM, trusted.NextRootFingerprint = "next-root", "next-fp"
	must.NoError(t, s.UpsertMTLSLinkCA(structs.MTLSLinkCAUpsertRequestType, 104, trusted, 103))

	dropped := trusted.Copy()
	dropped.NextRootPEM, dropped.NextRootFingerprint = "", ""
	must.NoError(t, s.UpsertMTLSLinkCA(structs.MTLSLinkCAUpsertRequestType, 105, dropped, 104))

	events := eventsFrom(t, s, "*", 100, 6)
	for index, want := range map[uint64]string{
		100: structs.TypeMTLSLinkCARequested,
		101: structs.TypeMTLSLinkCAInstalled,
		102: structs.TypeMTLSLinkCAUpdated,
		103: structs.TypeMTLSLinkCARequested,
		104: structs.TypeMTLSLinkCATrustUpdated,
		105: structs.TypeMTLSLinkCATrustUpdated,
	} {
		at := eventsAt(events, index)
		must.Len(t, 1, at, must.Sprintf("index %d", index))
		must.Eq(t, structs.TopicMTLSLinkCA, at[0].Topic)
		must.Eq(t, want, at[0].Type, must.Sprintf("index %d", index))
		must.Eq(t, "global.link", at[0].Key)
		payload := at[0].Payload.(*structs.MTLSLinkCAEvent).LinkCA
		must.Nil(t, payload.PendingKey)
		must.Nil(t, payload.SigningKey)
		must.Eq(t, "", payload.KeyID)
	}
	must.Eq(t, "cert-1", eventsAt(events, 101)[0].Payload.(*structs.MTLSLinkCAEvent).LinkCA.CertPEM)
	must.Eq(t, "csr-2", eventsAt(events, 103)[0].Payload.(*structs.MTLSLinkCAEvent).LinkCA.PendingCSR)
	must.Eq(t, "next-fp", eventsAt(events, 104)[0].Payload.(*structs.MTLSLinkCAEvent).LinkCA.NextRootFingerprint)
	for _, e := range events {
		mustNotContain(t, e, "secret-key", "key-id",
			base64.StdEncoding.EncodeToString([]byte("secret-key-1")),
			base64.StdEncoding.EncodeToString([]byte("secret-key-2")),
			base64.StdEncoding.EncodeToString([]byte("secret-key-3")))
	}
}

// TestStateStore_MTLSRootEventsACL checks the MTLSRoot topic through the
// event broker of the state store, with the ACL check of a real
// subscription: a token that is not a management token (namespace read) may
// subscribe, an unknown token may not, and the events it gets carry no key.
func TestStateStore_MTLSRootEventsACL(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	policy := &structs.ACLPolicy{Name: "read-only", Rules: `namespace "default" { policy = "read" }`}
	policy.SetHash()
	must.NoError(t, s.UpsertACLPolicies(structs.MsgTypeTestSetup, 10, []*structs.ACLPolicy{policy}))
	token := &structs.ACLToken{AccessorID: uuid.Generate(), SecretID: uuid.Generate(), Type: structs.ACLClientToken,
		Policies: []string{policy.Name}}
	token.SetHash()
	must.NoError(t, s.UpsertACLTokens(structs.MsgTypeTestSetup, 11, []*structs.ACLToken{token}))

	broker, err := s.EventBroker()
	must.NoError(t, err)
	request := func(secret string) *stream.SubscribeRequest {
		return &stream.SubscribeRequest{
			Topics:    map[structs.Topic][]string{structs.TopicMTLSRoot: {"*"}},
			Namespace: structs.DefaultNamespace,
			Token:     secret,
		}
	}
	_, _, err = broker.SubscribeWithACLCheck(request(uuid.Generate()))
	must.Error(t, err)
	sub, _, err := broker.SubscribeWithACLCheck(request(token.SecretID))
	must.NoError(t, err)
	defer sub.Unsubscribe()

	root := &structs.MTLSRoot{ID: "r1", Region: "global", PreparedAt: time.Now().UTC(),
		SigningKey: []byte("secret-key"), SigningKeyID: "key-id"}
	must.NoError(t, s.UpsertMTLSRoots(structs.MTLSRootsUpsertRequestType, 20, []*structs.MTLSRoot{root}, nil))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events, err := sub.Next(ctx)
	must.NoError(t, err)
	must.Len(t, 1, events.Events)
	e := events.Events[0]
	must.Eq(t, structs.TopicMTLSRoot, e.Topic)
	got := e.Payload.(*structs.MTLSRootEvent).Root
	must.Eq(t, "r1", got.ID)
	must.Nil(t, got.SigningKey)
	must.Eq(t, "", got.SigningKeyID)
	mustNotContain(t, e, "key-id", base64.StdEncoding.EncodeToString([]byte("secret-key")))
}
