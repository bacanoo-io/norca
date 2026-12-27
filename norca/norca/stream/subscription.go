// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// subscriptionStateOpen is the default state of a subscription. An open
	// subscription may receive new events.
	subscriptionStateOpen uint32 = 0

	// subscriptionStateClosed indicates that the subscription was closed, possibly
	// as a result of a change to an ACL token, and will not receive new events.
	// The subscriber must issue a new Subscribe request.
	subscriptionStateClosed uint32 = 1
)

// ErrSubscriptionClosed is a error signalling the subscription has been
// closed. The client should Unsubscribe, then re-Subscribe.
var ErrSubscriptionClosed = errors.New("subscription closed by server, client should resubscribe")
var ErrACLInvalid = errors.New("Provided ACL token is invalid for requested topics")

type Subscription struct {
	// state must be accessed atomically 0 means open, 1 means closed with reload
	state uint32

	req *SubscribeRequest

	// currentItem stores the current buffer item we are on. It
	// is mutated by calls to Next.
	currentItem *bufferItem

	// forceClosed is closed when forceClose is called. It is used by
	// EventBroker to cancel Next().
	forceClosed chan struct{}

	// unsub is a function set by EventBroker that is called to free resources
	// when the subscription is no longer needed.
	// It must be safe to call the function from multiple goroutines and the function
	// must be idempotent.
	unsub func()

	// aclObj is the resolved ACL of the subscription token, used to authorize
	// the individual events (see topicPolicies). It is nil
	// when the subscription was created without an ACL check, and is replaced
	// by the EventBroker when the token, its policies or roles change.
	aclObj atomic.Pointer[acl.ACL]

	// expires is when the token of the subscription expires, nil for never.
	expires *time.Time
}

type SubscribeRequest struct {
	Token     string
	Index     uint64
	Namespace string

	Topics map[structs.Topic][]string

	// StartExactlyAtIndex specifies if a subscription needs to
	// start exactly at the requested Index: it then receives every event
	// with an index at or after Index, or fails with ErrIndexNotAvailable if
	// the buffer can no longer guarantee that. If set to false,
	// the closest index in the buffer will be returned if there is not
	// an exact match
	StartExactlyAtIndex bool

	// ResolveACL, if set, resolves the ACL of Token when the subscription is
	// created with an ACL check and every time ACL tokens, policies or roles
	// change. If nil, Token is resolved as an ACL token secret ID.
	ResolveACL ACLResolver
}

func newSubscription(req *SubscribeRequest, item *bufferItem, unsub func()) *Subscription {
	return &Subscription{
		forceClosed: make(chan struct{}),
		req:         req,
		currentItem: item,
		unsub:       unsub,
	}
}

// Next returns the next events of the subscription and waits for them if there
// are none. It returns ErrSubscriptionClosed when the broker closed the
// subscription, and structs.ErrTokenExpired once its token has expired.
func (s *Subscription) Next(ctx context.Context) (structs.Events, error) {
	if s.expires != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadlineCause(ctx, *s.expires, structs.ErrTokenExpired)
		defer cancel()
	}
	if err := s.ended(); err != nil {
		return structs.Events{}, err
	}

	for {
		next, err := s.currentItem.Next(ctx, s.forceClosed)
		// Also after a success: the item may have been there when the
		// subscription ended.
		if ended := s.ended(); ended != nil {
			return structs.Events{}, ended
		}
		if err != nil {
			if errors.Is(context.Cause(ctx), structs.ErrTokenExpired) {
				err = structs.ErrTokenExpired
			}
			return structs.Events{}, err
		}
		s.currentItem = next

		events := s.filter(next)
		if len(events) == 0 {
			continue
		}
		return structs.Events{Index: next.Events.Index, Events: events}, nil
	}
}

// ended returns why the subscription gets no more events, nil while it does.
func (s *Subscription) ended() error {
	if atomic.LoadUint32(&s.state) == subscriptionStateClosed {
		return ErrSubscriptionClosed
	}
	if s.expires != nil && !time.Now().Before(*s.expires) {
		return structs.ErrTokenExpired
	}
	return nil
}

func (s *Subscription) NextNoBlock() ([]structs.Event, error) {
	for {
		next := s.currentItem.NextNoBlock()
		if err := s.ended(); err != nil {
			return nil, err
		}
		if next == nil {
			return nil, nil
		}
		s.currentItem = next

		events := s.filter(next)
		if len(events) == 0 {
			continue
		}
		return events, nil
	}
}

func (s *Subscription) Unsubscribe() {
	s.unsub()
}

// filter returns the events of the buffer item the subscription may receive.
func (s *Subscription) filter(item *bufferItem) []structs.Event {
	// The start item of an exact subscription can precede the requested
	// index when the buffer has not reached it yet.
	if s.req.StartExactlyAtIndex && item.Events.Index < s.req.Index {
		return nil
	}
	return authorizeEvents(s.aclObj.Load(), filter(s.req, item.Events.Events))
}

// refreshACL re-evaluates the subscription, which was created with an ACL check,
// against a newly resolved ACL object of its token. It returns false if the
// subscription is no longer allowed and must be closed. Otherwise the events are
// authorized with the new ACL object from now on.
func (s *Subscription) refreshACL(aclObj *acl.ACL) bool {
	if !aclAllowsSubscription(aclObj, s.req) {
		return false
	}
	s.aclObj.Store(aclObj)
	return true
}

// filter events to only those that match a subscriptions topic/keys/namespace
func filter(req *SubscribeRequest, events []structs.Event) []structs.Event {
	if len(events) == 0 {
		return nil
	}

	allTopicKeys := req.Topics[structs.TopicAll]

	// Return all events if subscribed to all namespaces and all topics
	if req.Namespace == "*" && len(allTopicKeys) == 1 && allTopicKeys[0] == string(structs.TopicAll) {
		return events
	}

	var result []structs.Event

	for _, event := range events {
		if req.Namespace != "*" && event.Namespace != "" && event.Namespace != req.Namespace {
			continue
		}

		// *[*] always matches
		if len(allTopicKeys) == 1 && allTopicKeys[0] == string(structs.TopicAll) {
			result = append(result, event)
			continue
		}

		keys := allTopicKeys

		if topicKeys, ok := req.Topics[event.Topic]; ok {
			keys = append(keys, topicKeys...)
		}

		if len(keys) == 1 && keys[0] == string(structs.TopicAll) {
			result = append(result, event)
			continue
		}

		for _, key := range keys {
			if eventMatchesKey(event, key) {
				result = append(result, event)
				break
			}
		}
	}

	return result
}

func eventMatchesKey(event structs.Event, key string) bool {
	if event.Key == key {
		return true
	}

	for _, fk := range event.FilterKeys {
		if fk == key {
			return true
		}
	}

	return topicKeyMatches(event.Topic, key, event.Key)
}
