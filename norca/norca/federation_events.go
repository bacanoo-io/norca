// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/nats-io/nats.go/jetstream"
)

// The events of the Federation topic. The pointer of the federation lives on
// the key current of the region's copy of fed-config in the account
// FEDERATION (the source in the origin, a mirror elsewhere), which is no Raft
// write: the leader watches the key and publishes an event in its event
// broker when the pair changes (federationPointerWatch), and the promotion
// hook of the server publishes the move of the origin (federationEventHook).
// A subscription to the topic is served by the leader (leaderEventTopics).

// publishFederationEvent publishes an event of the Federation topic of the
// type typ (TypeFederationPointerChanged or TypeFederationOriginPromoted).
func (s *Server) publishFederationEvent(typ string, ev structs.FederationEvent) {
	store := s.State()
	if store == nil {
		return
	}
	broker, err := store.EventBroker()
	if err != nil {
		return
	}
	index, _ := store.LatestIndex()
	broker.Publish(&structs.Events{
		Index:  index,
		Events: []structs.Event{federationEvent(typ, ev, index)},
	})
}

// federationEvent builds an event of the Federation topic. Its key is the
// region for a promotion and the object of the pointer otherwise. The event
// carries a copy of the pointer.
func federationEvent(typ string, ev structs.FederationEvent, index uint64) structs.Event {
	if ev.Pointer != nil {
		p := *ev.Pointer
		ev.Pointer = &p
	}
	key := ev.Region
	if typ != structs.TypeFederationOriginPromoted && ev.Pointer != nil {
		key = ev.Pointer.Object
	}
	return structs.Event{
		Topic:   structs.TopicFederation,
		Type:    typ,
		Key:     key,
		Index:   index,
		Payload: &ev,
	}
}

// federationEventHook is the promotion hook of the server: it publishes
// FederationOriginPromoted.
type federationEventHook struct {
	s *Server
}

var _ FederationPromotionHook = federationEventHook{}

// FederationOriginPromoted publishes the event of the promotion: the region,
// the epoch it recorded, and the pointer it wrote (nil without one).
func (h federationEventHook) FederationOriginPromoted(_ context.Context, region string, epoch uint64, pointer *structs.FederationPointer) {
	h.s.publishFederationEvent(structs.TypeFederationOriginPromoted, structs.FederationEvent{
		Region: region, Epoch: epoch, Pointer: pointer,
	})
}

// errFederationWatchRestart ends a watch of the key current that is to start
// again at once, on the stream as it is now.
var errFederationWatchRestart = errors.New("the stream of the federation config was made again")

// federationPointerWatch is the watch of the key current of one leadership.
// It emits FederationPointerChanged for a valid pointer whose pair differs
// from the pair of the last event it emitted. A value that is no pointer, a
// deleted key and a purged one emit nothing and leave the last pair as it is.
//
// It lives as long as the leadership: a restart of the watch within it (an
// error, or the stream made again, as when an old origin's copy becomes a
// mirror) keeps the last pair, so the same pair is not emitted twice. A new
// leader starts without one and emits the pointer it finds once.
//
// It may emit a pair lower than the last one. When the stream is made again,
// the watch notices it only at the next check of the stream (every
// FederationReconcileInterval, or when its updates end); until then its
// ordered consumer may reset onto the new stream and deliver an older value
// of the key, as an old origin's new mirror that has not caught up yet. The
// watch does not refuse such a pair, because a lower pair can also be a real
// change of the key: a publish after a value that is no pointer takes the
// first version of the recorded epoch, or of the epoch 1 without one
// (federationNextPair), which may be below the last event, and refusing it
// would hide that change for the rest of the leadership. A consumer orders
// the events by (epoch, version) and ignores a repeat and a lower pair.
//
// Only the goroutine of the retry loop that runs run uses it.
type federationPointerWatch struct {
	s *Server

	// last is the pair of the last event emitted, nil before the first.
	last *structs.FederationPair
}

// run watches the key current until ctx ends. It starts the watch again at
// once when the stream is made again; an error ends it, and the retry loop
// around it starts it again after a backoff.
func (w *federationPointerWatch) run(ctx context.Context, js jetstream.JetStream) error {
	for {
		err := w.watch(ctx, js)
		if !errors.Is(err, errFederationWatchRestart) || ctx.Err() != nil {
			return err
		}
	}
}

// watch waits for the stream of fed-config, watches its key current and
// hands each entry to observe. Every FederationReconcileInterval, and when
// the watch ends, it checks that the stream is still the one it watches: a
// stream made again (or gone) ends it with errFederationWatchRestart.
func (w *federationPointerWatch) watch(ctx context.Context, js jetstream.JetStream) error {
	interval := federationInterval(w.s.config.FederationReconcileInterval, federationReconcileDefault)
	stream, err := waitFederationConfigStream(ctx, js, interval)
	if err != nil || stream == nil {
		return err
	}
	created := stream.CachedInfo().Created
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return errFederationWatchRestart
	}
	if err != nil {
		return err
	}
	watcher, err := kv.Watch(ctx, structs.FederationCurrentKey)
	if err != nil {
		return err
	}
	defer func() { _ = watcher.Stop() }()
	w.s.federation.pointerWatches.Add(1)

	check := time.NewTicker(interval)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case entry, ok := <-watcher.Updates():
			if !ok {
				if federationConfigStreamChanged(ctx, js, created) {
					return errFederationWatchRestart
				}
				return errors.New("the watch of the federation pointer ended")
			}
			// nil marks the end of the values the watch started with.
			if entry != nil {
				w.observe(entry)
			}
		case <-check.C:
			if federationConfigStreamChanged(ctx, js, created) {
				return errFederationWatchRestart
			}
		}
	}
}

// observe emits the event of an entry of the key current when it holds a
// valid pointer of another pair than the last event.
func (w *federationPointerWatch) observe(entry jetstream.KeyValueEntry) {
	if entry.Operation() != jetstream.KeyValuePut || len(entry.Value()) == 0 {
		return
	}
	pointer, err := parseFederationPointer(entry.Value(), entry.Revision())
	if err != nil {
		w.s.logInvalidFederationPointer("federation: the key current holds no valid pointer, no event for it", err)
		return
	}
	pair := structs.FederationPair{Epoch: pointer.Epoch, Version: pointer.Version}
	if w.last != nil && *w.last == pair {
		return
	}
	w.last = &pair
	w.s.publishFederationEvent(structs.TypeFederationPointerChanged, structs.FederationEvent{
		Region: w.s.Region(), Epoch: pointer.Epoch, Pointer: pointer,
	})
}

// waitFederationConfigStream returns the stream of fed-config once it exists,
// looking every interval, or nil when ctx ends first. The reconcile loop
// makes it: the source in the origin, a mirror once the origin answers.
func waitFederationConfigStream(ctx context.Context, js jetstream.JetStream, interval time.Duration) (jetstream.Stream, error) {
	for {
		stream, err := js.Stream(ctx, bus.FederationConfigStream)
		if err == nil {
			return stream, nil
		}
		if !errors.Is(err, jetstream.ErrStreamNotFound) {
			if ctx.Err() != nil {
				return nil, nil
			}
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(interval):
		}
	}
}

// federationConfigStreamChanged reports whether the stream of fed-config is
// gone or is another one than the stream made at created. An error of the
// read reports no change.
func federationConfigStreamChanged(ctx context.Context, js jetstream.JetStream, created time.Time) bool {
	stream, err := js.Stream(ctx, bus.FederationConfigStream)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return true
	}
	if err != nil {
		return false
	}
	return !stream.CachedInfo().Created.Equal(created)
}
