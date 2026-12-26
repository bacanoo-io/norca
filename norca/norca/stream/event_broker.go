// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	"github.com/hashicorp/go-metrics"

	"github.com/hashicorp/go-hclog"
)

const (
	ACLCheckNodeRead   = "node-read"
	ACLCheckManagement = "management"
	aclCacheSize       = 32

	// DefaultEventBufferSize is the number of events held in memory when no
	// size is configured.
	DefaultEventBufferSize = 1000
)

var (
	// ErrIndexNotAvailable is returned when a subscription must start exactly
	// at an index, but events at or after that index are no longer (or were
	// never) in the buffer. The subscriber has to resynchronize its state,
	// for example by listing the objects again, and subscribe from the index
	// of that listing, or from the one after IndexGoneError.Missing when that
	// is higher.
	ErrIndexNotAvailable = errors.New("requested index is no longer available in the event buffer")

	// ErrExactIndexRequired is returned when a subscription asks to start
	// exactly at an index without giving one.
	ErrExactIndexRequired = errors.New("a non-zero index is required to start exactly at an index")
)

// IndexGoneError is the ErrIndexNotAvailable of a subscription whose events are not
// in the buffer.
type IndexGoneError struct {
	// Requested is the index that the subscription asked for.
	Requested uint64

	// Missing is the highest index at which events of the topics may be missing.
	// The state of the server had reached it before the subscription was refused,
	// so a listing after that holds all changes up to it, and the buffer has all
	// events after it. The index of the listing can be lower: it is that of the
	// last change of what is listed.
	Missing uint64
}

func (e *IndexGoneError) Error() string {
	return fmt.Sprintf("%v: requested index %d, events may be missing up to index %d",
		ErrIndexNotAvailable, e.Requested, e.Missing)
}

func (e *IndexGoneError) Unwrap() error { return ErrIndexNotAvailable }

type EventBrokerCfg struct {
	EventBufferSize int64
	Logger          hclog.Logger
}

type EventBroker struct {
	// mu protects subscriptions
	mu            sync.Mutex
	subscriptions *subscriptions

	// eventBuf stores a configurable amount of events in memory
	eventBuf *eventBuffer

	// publishCh is used to send messages from an active txn to a goroutine which
	// publishes events, so that publishing can happen asynchronously from
	// the Commit call in the FSM hot path.
	publishCh chan *structs.Events

	aclDelegate ACLDelegate
	aclCache    *structs.ACLCache[*acl.ACL]

	aclCh chan structs.Event

	logger hclog.Logger
}

// NewEventBroker returns an EventBroker for publishing change events.
// A goroutine is run in the background to publish events to an event buffer.
// Cancelling the context will shutdown the goroutine to free resources, and stop
// all publishing.
func NewEventBroker(ctx context.Context, aclDelegate ACLDelegate, cfg EventBrokerCfg) (*EventBroker, error) {
	if cfg.Logger == nil {
		cfg.Logger = hclog.NewNullLogger()
	}

	// Set the event buffer size to a minimum
	if cfg.EventBufferSize == 0 {
		cfg.EventBufferSize = DefaultEventBufferSize
	}

	buffer := newEventBuffer(cfg.EventBufferSize)
	e := &EventBroker{
		logger:      cfg.Logger.Named("event_broker"),
		eventBuf:    buffer,
		publishCh:   make(chan *structs.Events, 64),
		aclCh:       make(chan structs.Event, 10),
		aclDelegate: aclDelegate,
		aclCache:    structs.NewACLCache[*acl.ACL](aclCacheSize),
		subscriptions: &subscriptions{
			byToken: make(map[string]map[*SubscribeRequest]*Subscription),
		},
	}

	go e.handleUpdates(ctx)
	go e.handleACLUpdates(ctx)

	return e, nil
}

// Len returns the current length of the event buffer.
func (e *EventBroker) Len() int {
	return e.eventBuf.Len()
}

// Publish events to all subscribers of the event Topic.
func (e *EventBroker) Publish(events *structs.Events) {
	if len(events.Events) == 0 {
		return
	}

	// Notify the broker to check running subscriptions against potentially
	// updated ACL Token or Policy
	for _, event := range events.Events {
		if event.Topic == structs.TopicACLToken || event.Topic == structs.TopicACLPolicy {
			e.aclCh <- event
		}
	}

	e.publishCh <- events
}

// SubscribeWithACLCheck validates the SubscribeRequest's token and requested
// topics to ensure that the tokens privileges are sufficient. It will also
// return the token expiry time, if any. It is the callers responsibility to
// check this before publishing events to the caller.
func (e *EventBroker) SubscribeWithACLCheck(req *SubscribeRequest) (*Subscription, *time.Time, error) {
	aclObj, expiryTime, err := e.resolveACL(req.ResolveACL, req.Token)
	if err != nil || aclObj == nil {
		return nil, nil, structs.ErrPermissionDenied
	}

	if allowed := aclAllowsSubscription(aclObj, req); !allowed {
		return nil, nil, structs.ErrPermissionDenied
	}

	sub, err := e.subscribe(req, aclObj)
	if err != nil {
		return nil, nil, err
	}
	return sub, expiryTime, nil
}

// Subscribe returns a new Subscription for a given request. A Subscription
// will receive an initial empty currentItem value which points to the first item
// in the buffer. This allows the new subscription to call Next() without first checking
// for the current Item.
//
// A Subscription will start at the requested index, or as close as possible to
// the requested index if it is no longer in the buffer. If StartExactlyAtIndex is
// set, the subscription delivers every event with an index at or after the
// requested index, and ErrIndexNotAvailable is returned if events of the
// requested topics at or after that index may have been dropped from the
// buffer or predate it. A requested index the buffer has not reached yet is
// not an error; the subscription waits for it.
//
// When a caller is finished with the subscription it must call Subscription.Unsubscribe
// to free ACL tracking resources.
func (e *EventBroker) Subscribe(req *SubscribeRequest) (*Subscription, error) {
	return e.subscribe(req, nil)
}

// subscribe creates the subscription. A non-nil aclObj is used to authorize
// each event of topics that require per-event checks.
func (e *EventBroker) subscribe(req *SubscribeRequest, aclObj *acl.ACL) (*Subscription, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if req.StartExactlyAtIndex && req.Index == 0 {
		return nil, ErrExactIndexRequired
	}

	var head *bufferItem
	var offset int
	if req.Index != 0 {
		head, offset = e.eventBuf.StartAtClosest(req.Index)
	} else {
		head = e.eventBuf.Head()
	}
	if req.StartExactlyAtIndex {
		// The watermark is read after the start item was chosen: an item
		// dropped after this point makes the subscription fail with a
		// dropped-event error instead of skipping events silently.
		if missing := e.eventBuf.watermarks.missingAt(req.Topics); req.Index <= missing {
			return nil, &IndexGoneError{Requested: req.Index, Missing: missing}
		}
	} else if offset > 0 {
		metrics.SetGauge([]string{"server", "event_broker", "subscription", "request_offset"}, float32(offset))
		e.logger.Debug("requested index no longer in buffer", "requested", int(req.Index), "closest", int(head.Events.Index))
	}

	// Empty head so that calling Next on sub
	start := newBufferItem(&structs.Events{Index: req.Index})
	start.link.next.Store(head)
	close(start.link.nextCh)

	sub := newSubscription(req, start, e.subscriptions.unsubscribeFn(req))
	if aclObj != nil {
		sub.aclObj.Store(aclObj)
	}

	e.subscriptions.add(req, sub)
	return sub, nil
}

// SetBaseIndexes tells the broker that its state store was restored from a
// snapshot at the given index, so events up to that index were never
// published. byTopic optionally gives, per topic, the last index at which the
// restored state changed objects of that topic; it allows exact-index
// subscriptions to resume from an older index for topics that did not change
// since. Topics not in byTopic use index.
func (e *EventBroker) SetBaseIndexes(index uint64, byTopic map[structs.Topic]uint64) {
	e.eventBuf.watermarks.setBase(index, byTopic)
}

// RaiseBaseIndex tells the broker that the Raft log continues at index+1
// after a hole above the index of its restored state (Norca, MUK-16): a
// restore of an older snapshot (raft.Restore) jumps the log past the
// indexes its watchers saw, and the state then holds a history they don't
// know. An exact-index subscription at or below index is refused
// (ErrIndexNotAvailable), so a watcher lists again instead of resuming.
func (e *EventBroker) RaiseBaseIndex(index uint64) {
	e.eventBuf.watermarks.raiseBase(index)
}

// BaseIndex returns the index up to which the state was restored without events,
// or up to which the log had a hole (RaiseBaseIndex).
func (e *EventBroker) BaseIndex() uint64 {
	return e.eventBuf.watermarks.baseIndex()
}

// CloseAll closes all subscriptions
func (e *EventBroker) CloseAll() {
	e.subscriptions.closeAll()
}

func (e *EventBroker) handleUpdates(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			e.subscriptions.closeAll()
			return
		case update := <-e.publishCh:
			e.eventBuf.Append(update)
		}
	}
}

func (e *EventBroker) handleACLUpdates(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case update := <-e.aclCh:
			switch payload := update.Payload.(type) {
			case *structs.ACLTokenEvent:
				tokenSecretID := payload.SecretID()

				// Token was deleted
				if update.Type == structs.TypeACLTokenDeleted {
					e.subscriptions.closeSubscriptionsForTokens([]string{tokenSecretID})
					continue
				}

				resolve, ok := e.subscriptions.resolverFor(tokenSecretID)
				if !ok {
					// No subscriptions use the token.
					continue
				}

				// If broker cannot fetch state there is nothing more to do
				if resolve == nil && e.aclDelegate == nil {
					continue
				}

				aclObj, expiryTime, err := e.resolveACL(resolve, tokenSecretID)
				if err != nil || aclObj == nil {
					e.logger.Error("failed resolving ACL for secretID, closing subscriptions", "error", err)
					e.subscriptions.closeSubscriptionsForTokens([]string{tokenSecretID})
					continue
				}

				if expiryTime != nil && expiryTime.Before(time.Now().UTC()) {
					e.logger.Info("ACL token is expired, closing subscriptions")
					e.subscriptions.closeSubscriptionsForTokens([]string{tokenSecretID})
					continue
				}

				e.subscriptions.closeSubscriptionFunc(tokenSecretID, func(sub *Subscription) bool {
					return !sub.refreshACL(aclObj)
				})

			case *structs.ACLPolicyEvent, *structs.ACLRoleStreamEvent:
				// Re-evaluate each subscription permission since a policy or
				// role change may alter the permissions of the token being
				// used for the subscription.
				e.checkSubscriptionsAgainstACLChange()
			}
		}
	}
}

// checkSubscriptionsAgainstACLChange iterates over the brokers subscriptions
// and evaluates whether the token used for the subscription is still valid. A
// token may become invalid is the assigned policies or roles have been updated
// which removed the required permission. If the token is no long valid, the
// subscription is closed.
func (e *EventBroker) checkSubscriptionsAgainstACLChange() {
	e.mu.Lock()
	defer e.mu.Unlock()

	var aclSnapshot ACLTokenProvider
	for tokenSecretID, resolve := range e.subscriptions.resolvers() {
		// if tokenSecretID is empty ACLs were disabled at time of subscribing
		if tokenSecretID == "" {
			continue
		}

		var aclObj *acl.ACL
		var expiryTime *time.Time
		var err error
		switch {
		case resolve != nil:
			aclObj, expiryTime, err = resolve(tokenSecretID)
		case e.aclDelegate == nil:
			// If broker cannot fetch state there is nothing more to do
			continue
		default:
			if aclSnapshot == nil {
				aclSnapshot = e.aclDelegate.TokenProvider()
			}
			aclObj, expiryTime, err = aclObjFromSnapshotForTokenSecretID(aclSnapshot, e.aclCache, tokenSecretID)
		}
		if err != nil || aclObj == nil {
			e.logger.Debug("failed resolving ACL for secretID, closing subscriptions", "error", err)
			e.subscriptions.closeSubscriptionsForTokens([]string{tokenSecretID})
			continue
		}

		if expiryTime != nil && expiryTime.Before(time.Now().UTC()) {
			e.logger.Info("ACL token is expired, closing subscriptions")
			e.subscriptions.closeSubscriptionsForTokens([]string{tokenSecretID})
			continue
		}

		e.subscriptions.closeSubscriptionFunc(tokenSecretID, func(sub *Subscription) bool {
			return !sub.refreshACL(aclObj)
		})
	}
}

// resolveACL resolves the ACL object and expiry time of a subscription token
// with the subscription's resolver, or as an ACL token secret ID if it has
// none.
func (e *EventBroker) resolveACL(resolve ACLResolver, token string) (*acl.ACL, *time.Time, error) {
	if resolve != nil {
		return resolve(token)
	}
	return aclObjFromSnapshotForTokenSecretID(e.aclDelegate.TokenProvider(), e.aclCache, token)
}

func aclObjFromSnapshotForTokenSecretID(
	aclSnapshot ACLTokenProvider, aclCache *structs.ACLCache[*acl.ACL], tokenSecretID string) (
	*acl.ACL, *time.Time, error) {

	aclToken, err := aclSnapshot.ACLTokenBySecretID(nil, tokenSecretID)
	if err != nil {
		return nil, nil, err
	}

	if aclToken == nil {
		return nil, nil, structs.ErrTokenNotFound
	}
	if aclToken.IsExpired(time.Now().UTC()) {
		return nil, nil, structs.ErrTokenExpired
	}

	// Check if this is a management token
	if aclToken.Type == structs.ACLManagementToken {
		return acl.ManagementACL, aclToken.ExpirationTime, nil
	}

	aclPolicies := make([]*structs.ACLPolicy, 0, len(aclToken.Policies)+len(aclToken.Roles))

	for _, policyName := range aclToken.Policies {
		policy, err := aclSnapshot.ACLPolicyByName(nil, policyName)
		if err != nil {
			return nil, nil, errors.New("error finding acl policy")
		}
		if policy == nil {
			// Ignore policies that don't exist, since they don't grant any
			// more privilege.
			continue
		}
		aclPolicies = append(aclPolicies, policy)
	}

	// Iterate all the token role links, so we can unpack these and identify
	// the ACL policies.
	for _, roleLink := range aclToken.Roles {

		role, err := aclSnapshot.GetACLRoleByID(nil, roleLink.ID)
		if err != nil {
			return nil, nil, err
		}
		if role == nil {
			continue
		}

		for _, policyLink := range role.Policies {
			policy, err := aclSnapshot.ACLPolicyByName(nil, policyLink.Name)
			if err != nil {
				return nil, nil, errors.New("error finding acl policy")
			}
			if policy == nil {
				// Ignore policies that don't exist, since they don't grant any
				// more privilege.
				continue
			}
			aclPolicies = append(aclPolicies, policy)
		}
	}

	aclObj, err := structs.CompileACLObject(aclCache, aclPolicies)
	if err != nil {
		return nil, nil, err
	}
	return aclObj, aclToken.ExpirationTime, nil
}

type ACLTokenProvider interface {
	ACLTokenBySecretID(ws memdb.WatchSet, secretID string) (*structs.ACLToken, error)
	ACLPolicyByName(ws memdb.WatchSet, policyName string) (*structs.ACLPolicy, error)
	GetACLRoleByID(ws memdb.WatchSet, roleID string) (*structs.ACLRole, error)
}

type ACLDelegate interface {
	TokenProvider() ACLTokenProvider
}

// ACLResolver resolves the ACL object of a subscription token and the time
// the token expires, if it does. It returns an error if the token is not
// valid. A resolver allows subscription tokens other than ACL token secret
// IDs, such as workload identities.
type ACLResolver func(token string) (*acl.ACL, *time.Time, error)

func aclAllowsSubscription(aclObj *acl.ACL, subReq *SubscribeRequest) bool {
	for topic, keys := range subReq.Topics {
		if policy, ok := topicPolicies[topic]; ok && policy.allowSubscribe != nil {
			if !policy.allowSubscribe(aclObj, subReq.Namespace, keys) {
				return false
			}
			continue
		}

		switch topic {
		case structs.TopicDeployment,
			structs.TopicEvaluation,
			structs.TopicAllocation,
			structs.TopicJob,
			structs.TopicService:
			if ok := aclObj.AllowNsOp(subReq.Namespace, acl.NamespaceCapabilityReadJob); !ok {
				return false
			}
		case structs.TopicNode:
			if ok := aclObj.AllowNodeRead(); !ok {
				return false
			}
		case structs.TopicNodePool:
			// Require management token for node pools since we can't filter
			// out node pools the token doesn't have access to.
			if ok := aclObj.IsManagement(); !ok {
				return false
			}
		case structs.TopicQuota:
			if ok := aclObj.AllowQuotaRead(); !ok {
				return false
			}
		case structs.TopicAdmissionPolicy:
			if ok := aclObj.AllowAdmissionRead(); !ok {
				return false
			}
		default:
			if ok := aclObj.IsManagement(); !ok {
				return false
			}
		}
	}

	return true
}

func (s *Subscription) forceClose() {
	if atomic.CompareAndSwapUint32(&s.state, subscriptionStateOpen, subscriptionStateClosed) {
		close(s.forceClosed)
	}
}

type subscriptions struct {
	// mu for byToken. If both subscription.mu and EventBroker.mu need
	// to be held, EventBroker mutex MUST always be acquired first.
	mu sync.RWMutex

	// byToken is an mapping of active Subscriptions indexed by a token and
	// a pointer to the request.
	// When the token is modified all subscriptions under that token will be
	// reloaded.
	// A subscription may be unsubscribed by using the pointer to the request.
	byToken map[string]map[*SubscribeRequest]*Subscription
}

func (s *subscriptions) add(req *SubscribeRequest, sub *Subscription) {
	s.mu.Lock()
	defer s.mu.Unlock()

	subsByToken, ok := s.byToken[req.Token]
	if !ok {
		subsByToken = make(map[*SubscribeRequest]*Subscription)
		s.byToken[req.Token] = subsByToken
	}
	subsByToken[req] = sub
}

// resolverFor returns the ACL resolver of the subscriptions of a token, and
// false if no subscription uses the token. All subscriptions of a token are
// created by the same server, so their resolvers are equivalent.
func (s *subscriptions) resolverFor(token string) (ACLResolver, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for req := range s.byToken[token] {
		return req.ResolveACL, true
	}
	return nil, false
}

// resolvers returns the ACL resolver of each token used by subscriptions.
func (s *subscriptions) resolvers() map[string]ACLResolver {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make(map[string]ACLResolver, len(s.byToken))
	for token, subs := range s.byToken {
		for req := range subs {
			result[token] = req.ResolveACL
			break
		}
	}
	return result
}

func (s *subscriptions) closeSubscriptionsForTokens(tokenSecretIDs []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, secretID := range tokenSecretIDs {
		if subs, ok := s.byToken[secretID]; ok {
			for _, sub := range subs {
				sub.forceClose()
			}
		}
	}
}

func (s *subscriptions) closeSubscriptionFunc(tokenSecretID string, fn func(*Subscription) bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, sub := range s.byToken[tokenSecretID] {
		if fn(sub) {
			sub.forceClose()
		}
	}
}

// unsubscribeFn returns a function that the subscription will call to remove
// itself from the subsByToken.
// This function is returned as a closure so that the caller doesn't need to keep
// track of the SubscriptionRequest, and can not accidentally call unsubscribeFn with the
// wrong pointer.
func (s *subscriptions) unsubscribeFn(req *SubscribeRequest) func() {
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()

		subsByToken, ok := s.byToken[req.Token]
		if !ok {
			return
		}

		sub := subsByToken[req]
		if sub == nil {
			return
		}

		// close the subscription
		sub.forceClose()

		delete(subsByToken, req)
		if len(subsByToken) == 0 {
			delete(s.byToken, req.Token)
		}
	}
}

func (s *subscriptions) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, byRequest := range s.byToken {
		for _, sub := range byRequest {
			sub.forceClose()
		}
	}
}
