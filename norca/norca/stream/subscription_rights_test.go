// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	readJobsOfAll     = `namespace "*" { capabilities = ["read-job"] }`
	readJobsOfDefault = `namespace "default" { capabilities = ["read-job"] }`
	readNoJobs        = `namespace "default" { capabilities = ["list-jobs"] }`
)

// jobEvents are events of a job in each of the namespaces.
func jobEvents(index uint64, namespaces ...string) *structs.Events {
	events := &structs.Events{Index: index}
	for _, namespace := range namespaces {
		events.Events = append(events.Events, structs.Event{Topic: structs.TopicJob, Key: "job", Namespace: namespace, Index: index})
	}
	return events
}

// aclEvents are the events of the change of one ACL object of each kind that
// can change the rights of a token that exists.
func aclEvents(token string) map[string]structs.Event {
	aclToken := structs.NewACLTokenEvent(&structs.ACLToken{SecretID: token})
	role := &structs.ACLRoleStreamEvent{ACLRole: &structs.ACLRole{ID: "r"}}
	policy := &structs.ACLPolicyEvent{ACLPolicy: &structs.ACLPolicy{Name: "p"}}
	return map[string]structs.Event{
		"token updated":  {Topic: structs.TopicACLToken, Type: structs.TypeACLTokenUpserted, Payload: aclToken},
		"token deleted":  {Topic: structs.TopicACLToken, Type: structs.TypeACLTokenDeleted, Payload: aclToken},
		"policy updated": {Topic: structs.TopicACLPolicy, Type: structs.TypeACLPolicyUpserted, Payload: policy},
		"policy deleted": {Topic: structs.TopicACLPolicy, Type: structs.TypeACLPolicyDeleted, Payload: policy},
		"role updated":   {Topic: structs.TopicACLRole, Type: structs.TypeACLRoleUpserted, Payload: role},
		"role deleted":   {Topic: structs.TopicACLRole, Type: structs.TypeACLRoleDeleted, Payload: role},
	}
}

func subscribeJobs(broker *EventBroker, resolve ACLResolver) (*Subscription, error) {
	sub, _, err := broker.SubscribeWithACLCheck(&SubscribeRequest{
		Token:      "workload-identity",
		Namespace:  structs.AllNamespacesSentinel,
		Topics:     map[structs.Topic][]string{structs.TopicJob: {"*"}},
		ResolveACL: resolve,
	})
	return sub, err
}

// The events after a change of an ACL object meet the rights after it, for each
// kind of object: the subscription is closed when the token has no right left,
// and gets no event of what it may not see any more otherwise.
func TestSubscription_RightsOfTheEvent(t *testing.T) {
	ci.Parallel(t)
	// open returns a subscription of a token whose rights change to rules with
	// the first event, before the others.
	open := func(t *testing.T, change structs.Event, rules string, others ...*structs.Events) *Subscription {
		broker, err := NewEventBroker(t.Context(), nil, EventBrokerCfg{})
		must.NoError(t, err)
		resolver := &testResolver{rules: readJobsOfAll}
		sub, err := subscribeJobs(broker, resolver.resolve)
		must.NoError(t, err)
		resolver.set(rules, nil)
		broker.Publish(&structs.Events{Index: 1, Events: []structs.Event{change}})
		for _, events := range others {
			broker.Publish(events)
		}
		return sub
	}

	for name, change := range aclEvents("workload-identity") {
		t.Run(name, func(t *testing.T) {
			// Whether the change or the event was handled first was a matter
			// of chance: once is not enough.
			for range 50 {
				sub := open(t, change, readNoJobs, jobEvents(2, "default"))
				got, err := sub.Next(t.Context())
				must.SliceEmpty(t, got.Events)
				must.ErrorIs(t, err, ErrSubscriptionClosed)
			}
			if change.Type == structs.TypeACLTokenDeleted {
				return
			}
			for range 50 {
				sub := open(t, change, readJobsOfDefault, jobEvents(2, "prod"), jobEvents(3, "default", "prod"))
				got, err := sub.Next(t.Context())
				must.NoError(t, err)
				must.Len(t, 1, got.Events)
				must.Eq(t, "default", got.Events[0].Namespace)
			}
		})
	}
}

// A right that is taken away while a subscription is being opened is taken from
// that subscription too.
func TestSubscription_RightsChangeWhileOpening(t *testing.T) {
	ci.Parallel(t)
	for name, change := range aclEvents("workload-identity") {
		t.Run(name, func(t *testing.T) {
			broker, err := NewEventBroker(t.Context(), nil, EventBrokerCfg{})
			must.NoError(t, err)
			resolver := &testResolver{rules: readJobsOfAll}
			sub, err := subscribeJobs(broker, func(token string) (*acl.ACL, *time.Time, error) {
				aclObj, expiry, err := resolver.resolve(token)
				if resolver.callCount() == 1 {
					// The rights are read; now they change.
					resolver.set(readNoJobs, nil)
					broker.Publish(&structs.Events{Index: 1, Events: []structs.Event{change}})
					// Time for a broker that does not wait for the
					// subscription to handle the change.
					time.Sleep(100 * time.Millisecond)
				}
				return aclObj, expiry, err
			})
			must.NoError(t, err)
			defer sub.Unsubscribe()
			broker.Publish(jobEvents(2, "default"))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			got, err := sub.Next(ctx)
			must.SliceEmpty(t, got.Events)
			must.ErrorIs(t, err, ErrSubscriptionClosed)
		})
	}
}

// The subscriptions without a token are those of the anonymous token, whose
// rights can change as those of any other, and those of the server itself,
// which have no ACL check and stay.
func TestSubscription_RightsOfAnonymousToken(t *testing.T) {
	ci.Parallel(t)
	broker, err := NewEventBroker(t.Context(), nil, EventBrokerCfg{})
	must.NoError(t, err)
	resolver := &testResolver{rules: readJobsOfAll}
	topics := map[structs.Topic][]string{structs.TopicJob: {"*"}}
	anonymous, _, err := broker.SubscribeWithACLCheck(&SubscribeRequest{Namespace: "default", Topics: topics,
		ResolveACL: func(string) (*acl.ACL, *time.Time, error) { return resolver.resolve("workload-identity") }})
	must.NoError(t, err)
	defer anonymous.Unsubscribe()
	internal, err := broker.Subscribe(&SubscribeRequest{Namespace: "default", Topics: topics})
	must.NoError(t, err)
	defer internal.Unsubscribe()

	resolver.set(readNoJobs, nil)
	broker.Publish(&structs.Events{Index: 1, Events: []structs.Event{aclEvents("")["policy updated"]}})
	broker.Publish(jobEvents(2, "default"))
	got, err := internal.Next(t.Context())
	must.NoError(t, err)
	must.Eq(t, 2, got.Index)
	_, err = anonymous.Next(t.Context())
	must.ErrorIs(t, err, ErrSubscriptionClosed)
}

// A subscription ends when its token expires, also when there are no events.
func TestSubscription_TokenExpires(t *testing.T) {
	ci.Parallel(t)
	broker, err := NewEventBroker(t.Context(), nil, EventBrokerCfg{})
	must.NoError(t, err)

	idle := &testResolver{rules: readJobsOfAll, expiry: pointer.Of(time.Now().Add(200 * time.Millisecond))}
	sub, err := subscribeJobs(broker, idle.resolve)
	must.NoError(t, err)
	defer sub.Unsubscribe()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = sub.Next(ctx)
	must.ErrorIs(t, err, structs.ErrTokenExpired)

	// An event that waits already is not delivered after the end.
	broker.Publish(jobEvents(1, "default"))
	_, err = sub.Next(ctx)
	must.ErrorIs(t, err, structs.ErrTokenExpired)
	_, err = sub.NextNoBlock()
	must.ErrorIs(t, err, structs.ErrTokenExpired)

	// The context of the caller ends the wait as before.
	later := &testResolver{rules: readJobsOfAll, expiry: pointer.Of(time.Now().Add(time.Hour))}
	sub, err = subscribeJobs(broker, later.resolve)
	must.NoError(t, err)
	defer sub.Unsubscribe()
	ended, end := context.WithCancel(t.Context())
	end()
	for err == nil {
		_, err = sub.Next(ended)
	}
	must.ErrorIs(t, err, context.Canceled)
}
