// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/shoenig/test/must"
)

// federationEventWait bounds the wait for an event of the Federation topic.
const federationEventWait = 60 * time.Second

// subscribeFederationEvents subscribes to the Federation topic of the server
// with the ACL check of token.
func subscribeFederationEvents(t *testing.T, s *Server, token string) *stream.Subscription {
	t.Helper()
	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	sub, _, err := broker.SubscribeWithACLCheck(&stream.SubscribeRequest{
		Token:  token,
		Topics: map[structs.Topic][]string{structs.TopicFederation: {"*"}},
	})
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)
	return sub
}

// nextFederationEvent returns the next event of the subscription, which only
// holds the Federation topic, and checks its payload.
func nextFederationEvent(t *testing.T, sub *stream.Subscription) (structs.Event, *structs.FederationEvent) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), federationEventWait)
	defer cancel()
	for {
		events, err := sub.Next(ctx)
		must.NoError(t, err)
		for _, ev := range events.Events {
			must.Eq(t, structs.TopicFederation, ev.Topic)
			payload, ok := ev.Payload.(*structs.FederationEvent)
			must.True(t, ok, must.Sprintf("payload %T", ev.Payload))
			return ev, payload
		}
	}
}

// waitFederationEvent returns the first event of the subscription of the type
// typ whose payload passes match, skipping the others.
func waitFederationEvent(t *testing.T, sub *stream.Subscription, typ string, match func(*structs.FederationEvent) bool) (structs.Event, *structs.FederationEvent) {
	t.Helper()
	deadline := time.Now().Add(federationEventWait)
	for time.Now().Before(deadline) {
		ev, payload := nextFederationEvent(t, sub)
		if ev.Type == typ && match(payload) {
			return ev, payload
		}
		t.Logf("skipping the event %s %s: %+v", ev.Type, ev.Key, payload.Pointer)
	}
	t.Fatalf("no event %s", typ)
	return structs.Event{}, nil
}

// A publish emits FederationPointerChanged with the pointer it wrote, keyed by
// the object, to a subscriber with federation read. A value on current that
// is no pointer emits nothing. After the leader restarts its watch (the
// stream made again), the pair it emitted last is not emitted again; the next
// pair is.
func TestFederationEvents_PointerChanged(t *testing.T) {
	ci.Parallel(t)

	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion})
	reader := mock.CreatePolicyAndToken(t, s.State(), 1001, "fed-read", `federation { policy = "read" }`)
	sub := subscribeFederationEvents(t, s, reader.SecretID)

	pair := structs.FederationPair{Epoch: 1, Version: 1}
	key := newFedTestKey(t)
	envelope, digest := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles("events", ""), ".", pair, key)
	resp, err := fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key))
	must.NoError(t, err)

	ev, payload := nextFederationEvent(t, sub)
	must.Eq(t, structs.TypeFederationPointerChanged, ev.Type)
	must.Eq(t, resp.Pointer.Object, ev.Key)
	must.Eq(t, "", ev.Namespace)
	must.Eq(t, fedEndpointRegion, payload.Region)
	must.Eq(t, uint64(1), payload.Epoch)
	must.NotNil(t, payload.Pointer)
	must.Eq(t, resp.Pointer, *payload.Pointer)

	// No event for a value that is no pointer: the next event is the one of
	// the pair written last. The watch logs the value's revision before the
	// stream is deleted, so it did see the value. In this origin only the
	// watch logs such a value (logInvalidFederationPointer): the other callers
	// serve an old origin, the promotion of a mirror and a recorded
	// promotion, none of which this origin has.
	js := federationJS(t, s)
	kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
	must.NoError(t, err)
	invalid, err := kv.Put(t.Context(), structs.FederationCurrentKey, []byte(jetStreamAPIAnswer))
	must.NoError(t, err)
	waitFederation(t, func() error {
		if got := s.federation.warnedPointer.Load(); got != invalid {
			return fmt.Errorf("the revision %d logged as no pointer, want %d", got, invalid)
		}
		return nil
	})

	// The stream made again: the watch starts again on the new one.
	before := s.federation.pointerWatches.Load()
	must.NoError(t, js.DeleteStream(t.Context(), bus.FederationConfigStream))
	waitFederation(t, func() error {
		if got := s.federation.pointerWatches.Load(); got <= before {
			return fmt.Errorf("%d watches of the pointer, want more than %d", got, before)
		}
		return nil
	})

	// The same pair again emits nothing; the next pair does.
	putFederationPointer(t, js, resp.Pointer)
	next := structs.FederationPointer{
		Epoch: 1, Version: 2, Digest: digest, Object: structs.FederationObjectName(1, 2, digest),
	}
	putFederationPointer(t, js, next)
	ev, payload = nextFederationEvent(t, sub)
	must.Eq(t, structs.TypeFederationPointerChanged, ev.Type)
	must.Eq(t, next.Object, ev.Key)
	must.NotNil(t, payload.Pointer)
	must.Eq(t, next, *payload.Pointer)
}

// A subscription to the Federation topic needs federation read: a token
// without the federation rule, or with deny, is refused at subscribe.
func TestFederationEvents_ACL(t *testing.T) {
	ci.Parallel(t)

	s, _ := startFederationEndpointServer(t, []string{fedEndpointRegion})
	reader := mock.CreatePolicyAndToken(t, s.State(), 1001, "fed-read", `federation { policy = "read" }`)
	publisher := mock.CreatePolicyAndToken(t, s.State(), 1003, "fed-publish", `federation { policy = "publish" }`)
	denied := mock.CreatePolicyAndToken(t, s.State(), 1005, "fed-deny", `federation { policy = "deny" }`)
	operator := mock.CreatePolicyAndToken(t, s.State(), 1007, "operator", `operator { policy = "read" }`+"\n"+
		mock.NamespacePolicy("*", "read", nil))

	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	req := func(token string) *stream.SubscribeRequest {
		return &stream.SubscribeRequest{
			Token:  token,
			Topics: map[structs.Topic][]string{structs.TopicFederation: {"*"}},
		}
	}
	for name, token := range map[string]string{"anonymous": "", "deny": denied.SecretID, "no rule": operator.SecretID} {
		_, _, err := broker.SubscribeWithACLCheck(req(token))
		must.ErrorIs(t, err, structs.ErrPermissionDenied, must.Sprint(name))
	}
	for name, token := range map[string]string{"read": reader.SecretID, "publish": publisher.SecretID} {
		sub, _, err := broker.SubscribeWithACLCheck(req(token))
		must.NoError(t, err, must.Sprint(name))
		sub.Unsubscribe()
	}
}

// An origin move emits FederationOriginPromoted in the new origin, keyed by
// its region, with the epoch of the promotion and the pointer it wrote, and
// the watch of the new origin emits that pointer.
func TestFederationEvents_Promoted(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	servers := startFederationRegions(t, "eu", regions...)
	js := federationJSByRegion(t, servers)
	waitFederationStreams(t, servers, js, "eu", regions)

	broker, err := servers["us"].State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics: map[structs.Topic][]string{structs.TopicFederation: {"*"}},
	})
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)

	d := pruneDigest("e")
	object := structs.FederationObjectName(1, 1, d)
	first := structs.FederationPointer{Epoch: 1, Version: 1, Digest: d, Object: object}
	putFederationPointer(t, js["eu"], first)

	// The mirror of us holds the pointer: its watch emits it.
	_, payload := waitFederationEvent(t, sub, structs.TypeFederationPointerChanged, func(p *structs.FederationEvent) bool {
		return p.Pointer != nil && *p.Pointer == first
	})
	must.Eq(t, "us", payload.Region)

	for _, region := range []string{"eu", "ap", "us"} {
		cfg := servers[region].GetConfig().Copy()
		cfg.Federation = &config.FederationConfig{Origin: "us", Regions: regions}
		must.NoError(t, servers[region].Reload(cfg))
	}

	// The promotion writes the pointer before it calls the hook, but the watch
	// sees the write on its own: the two events come in either order.
	promoted := structs.FederationPointer{Epoch: 2, Version: 1, Digest: d, Object: object}
	var sawPromoted, sawPointer bool
	deadline := time.Now().Add(federationEventWait)
	for !sawPromoted || !sawPointer {
		must.True(t, time.Now().Before(deadline), must.Sprintf("promoted %v, pointer %v", sawPromoted, sawPointer))
		ev, payload := nextFederationEvent(t, sub)
		switch {
		case ev.Type == structs.TypeFederationOriginPromoted:
			must.False(t, sawPromoted, must.Sprint("a second promotion event"))
			sawPromoted = true
			must.Eq(t, "us", ev.Key)
			must.Eq(t, "us", payload.Region)
			must.Eq(t, uint64(2), payload.Epoch)
			must.NotNil(t, payload.Pointer)
			must.Eq(t, promoted, *payload.Pointer)
		case payload.Pointer != nil && *payload.Pointer == promoted:
			must.False(t, sawPointer, must.Sprint("a second event of the promoted pointer"))
			sawPointer = true
			must.Eq(t, structs.TypeFederationPointerChanged, ev.Type)
			must.Eq(t, object, ev.Key)
			must.Eq(t, "us", payload.Region)
			must.Eq(t, uint64(2), payload.Epoch)
		default:
			t.Fatalf("unexpected event %s %s: %+v", ev.Type, ev.Key, payload)
		}
	}

	// No late repeat of either event: three reconcile passes and checks of
	// the watch (one per second in these servers) emit nothing more.
	mustNoFederationEvent(t, sub, 3*time.Second)
}

// mustNoFederationEvent fails when the subscription delivers an event within
// d.
func mustNoFederationEvent(t *testing.T, sub *stream.Subscription, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	events, err := sub.Next(ctx)
	if err == nil {
		for _, ev := range events.Events {
			t.Errorf("unexpected event %s %s: %+v", ev.Type, ev.Key, ev.Payload)
		}
		t.FailNow()
	}
	must.ErrorIs(t, err, context.DeadlineExceeded)
}

// Two events of the topic at one Raft index are two messages of the event
// stream of the bus: a promotion keeps the object, so the key alone does not
// tell them apart. The topic goes to the admin event stream.
func TestFederationEvents_BusDeduplication(t *testing.T) {
	ci.Parallel(t)

	d := pruneDigest("f")
	object := structs.FederationObjectName(1, 3, d)
	id := func(typ string, ev structs.FederationEvent) string {
		e := federationEvent(typ, ev, 7)
		return bus.EventMsgID("global", &bus.Event{
			Index: e.Index, Topic: string(e.Topic), Type: e.Type, Namespace: e.Namespace, Key: e.Key,
			Unique: busEventUnique(&e),
		})
	}
	before := structs.FederationEvent{Region: "us", Epoch: 1, Pointer: &structs.FederationPointer{Epoch: 1, Version: 3, Digest: d, Object: object}}
	after := structs.FederationEvent{Region: "us", Epoch: 2, Pointer: &structs.FederationPointer{Epoch: 2, Version: 3, Digest: d, Object: object}}
	must.NotEq(t, id(structs.TypeFederationPointerChanged, before), id(structs.TypeFederationPointerChanged, after))
	must.Eq(t, id(structs.TypeFederationPointerChanged, after), id(structs.TypeFederationPointerChanged, after))
	must.NotEq(t,
		id(structs.TypeFederationOriginPromoted, structs.FederationEvent{Region: "us", Epoch: 2}),
		id(structs.TypeFederationOriginPromoted, structs.FederationEvent{Region: "us", Epoch: 3}))

	ev := federationEvent(structs.TypeFederationOriginPromoted, after, 7)
	must.Eq(t, "us", ev.Key)
	must.True(t, busAdminEvent(&ev))
}
