// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package controller_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"
	"github.com/bacanoo-io/norca/norca/controller/fake"
	"github.com/shoenig/test/must"
)

// reconciled records the keys that a controller reconciles.
type reconciled struct {
	mu   sync.Mutex
	keys []string
}

func (r *reconciled) Reconcile(_ context.Context, key controller.ObjectKey) (time.Duration, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keys = append(r.keys, key.Name)
	return 0, nil
}

func (r *reconciled) count(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, k := range r.keys {
		if k == name {
			n++
		}
	}
	return n
}

// runWidgets runs a controller of widgets until the test ends.
func runWidgets(t *testing.T, b controller.Backend, r controller.Reconciler, opts controller.Options) {
	t.Helper()
	opts.Name, opts.Kind, opts.Logger = "widgets", widgetKind, testLogger(t)
	c, err := controller.New(b, r, opts)
	must.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// putOwnedJob stores a job that the widget of the name owns.
func putOwnedJob(b *fake.Backend, id, owner string) {
	job := &api.Job{ID: &id}
	controller.SetOwner(job, &controller.Object{Kind: widgetKind, Key: controller.ObjectKey{Namespace: "default", Name: owner}})
	b.PutJob(job)
}

// A token that may not subscribe to the event stream does not cut a
// controller off from the changes of its jobs: they are polled, as the
// objects are.
func TestOwnedJobsSource_PollsWithoutTheEventStream(t *testing.T) {
	b := fake.New()
	b.SetStreamForbidden(true)
	putWidget(b, "default", "a", `{}`)
	putOwnedJob(b, "job-a", "a")
	r := &reconciled{}
	runWidgets(t, b, r, controller.Options{OwnsJobs: true, ResyncPeriod: -1})
	waitFor(t, "the first reconcile", func() bool { return r.count("a") > 0 })
	// The objects and the jobs are both polled now.
	waitFor(t, "the jobs are polled", func() bool { return b.Calls("ListJobs") >= 2 })
	time.Sleep(100 * time.Millisecond)

	before := r.count("a")
	b.RemoveJob("default", "job-a", false)
	waitFor(t, "the owner of the stopped job is reconciled", func() bool { return r.count("a") > before })
}

// An object that was deleted while no controller ran is in no listing of the
// objects any more. Its jobs still name it, so it is reconciled, and the
// controller can clean up after it.
func TestOwnedJobsSource_OwnerDeletedWhileNoControllerRan(t *testing.T) {
	for name, mode := range map[string]controller.WatchMode{
		"event stream": controller.WatchAuto,
		"polling":      controller.WatchPoll,
	} {
		t.Run(name, func(t *testing.T) {
			b := fake.New()
			putWidget(b, "default", "other", `{}`)
			putOwnedJob(b, "job-gone", "gone")
			r := &reconciled{}
			runWidgets(t, b, r, controller.Options{OwnsJobs: true, WatchMode: mode, ResyncPeriod: -1})
			waitFor(t, "the owner is reconciled", func() bool { return r.count("gone") > 0 })
		})
	}
}

// heldStream holds the first subscription to a topic back until it is
// released, like a slow round trip.
type heldStream struct {
	controller.Backend
	topic   api.Topic
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (h *heldStream) Stream(ctx context.Context, namespace string, topics map[api.Topic][]string, index uint64, exact bool) (<-chan *api.Events, error) {
	if _, ok := topics[h.topic]; ok {
		h.once.Do(func() {
			close(h.entered)
			<-h.release
		})
	}
	return h.Backend.Stream(ctx, namespace, topics, index, exact)
}

// A source without a listing of its own has no index to subscribe from. A
// change on the way of its subscription is in no event, so every object is
// reconciled after the subscription stands.
func TestEventSource_ChangeBeforeTheSubscriptionStands(t *testing.T) {
	f := fake.New()
	putWidget(f, "default", "a", `{}`)
	b := &heldStream{Backend: f, topic: api.TopicService, entered: make(chan struct{}), release: make(chan struct{})}

	// The state outside of the objects, and what the last reconcile saw of it.
	var state, seen, reconciles atomic.Int64
	runWidgets(t, b, controller.ReconcilerFunc(func(context.Context, controller.ObjectKey) (time.Duration, error) {
		seen.Store(state.Load())
		reconciles.Add(1)
		return 0, nil
	}), controller.Options{ResyncPeriod: -1, Sources: []controller.Source{&controller.EventSource{
		SourceName: "services",
		Topics:     map[api.Topic][]string{api.TopicService: {"*"}},
		Map: func(*api.Event, *controller.SourceContext) []controller.ObjectKey {
			return []controller.ObjectKey{{Namespace: "default", Name: "a"}}
		},
	}}})
	<-b.entered
	waitFor(t, "the first reconcile", func() bool { return reconciles.Load() > 0 })
	time.Sleep(200 * time.Millisecond) // the queue is empty

	state.Store(1)
	f.Publish(api.Event{Topic: api.TopicService, Type: "ServiceRegistration", Key: "x", Namespace: "default"})
	close(b.release)
	waitFor(t, "the change is reconciled", func() bool { return seen.Load() == 1 })
}

// A listing that fails after the subscription is made again.
func TestSourceContext_ListingFailsAfterTheSubscription(t *testing.T) {
	b := fake.New()
	putWidget(b, "default", "a", `{}`)
	src := &listedSource{failing: 2}
	runWidgets(t, b, &reconciled{}, controller.Options{ResyncPeriod: -1, Sources: []controller.Source{src}})
	// Listed, subscribed and failed, listed again, subscribed and listed.
	waitFor(t, "the source is listed again", func() bool { return src.lists.Load() == 4 })
}

// listedSource watches with a listing that has no index.
type listedSource struct {
	failing int64 // the number of the listing that fails
	lists   atomic.Int64
}

func (s *listedSource) Name() string { return "listed" }

func (s *listedSource) Run(ctx context.Context, sc *controller.SourceContext) {
	sc.Watch(ctx, s.Name(), map[api.Topic][]string{api.TopicService: {"*"}},
		func(context.Context) (uint64, error) {
			if s.lists.Add(1) == s.failing {
				return 0, controller.NewStatusError(500, "no leader")
			}
			return 0, nil
		},
		func(context.Context, *api.Event) error { return nil })
}
