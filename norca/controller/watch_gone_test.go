// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package controller_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"
	"github.com/bacanoo-io/norca/norca/controller/fake"
	"github.com/shoenig/test/must"
)

// quietObject makes a backend with one object, and events of its topic after it
// that are not in the buffer any more: the index of a listing is lower than the
// one from which the server has all events.
func quietObject() *fake.Backend {
	b := fake.New()
	putWidget(b, "default", "a", `{}`)
	for range 5 {
		b.Publish(api.Event{Topic: api.TopicVariables, Type: "Other", Key: "other", Namespace: "default"})
	}
	b.TruncateEvents(b.Index() + 1)
	return b
}

// An informer whose objects did not change for a while lists once more after 410
// Gone, when its new subscription stands.
func TestInformer_GoneAfterItsOwnListing(t *testing.T) {
	b := quietObject()
	inf, _ := startInformer(t, b, controller.InformerOptions{})

	time.Sleep(300 * time.Millisecond)
	must.Eq(t, 2, b.Calls("ListVariables"))
	must.Eq(t, 2, b.Calls("Stream"))

	putWidget(b, "default", "b", `{}`)
	waitFor(t, "event after the listing", func() bool { return len(inf.List()) == 2 })
	must.Eq(t, 2, b.Calls("ListVariables"))
}

// On a busy server an event leaves the buffer between any two requests: whatever
// index a refusal names is gone by the time of the next request. The informer
// watches after one listing all the same.
func TestInformer_GoneOnABusyServer(t *testing.T) {
	b := quietObject()
	inf, err := controller.NewInformer(widgetKind, b, &busyEvents{b}, controller.InformerOptions{Logger: testLogger(t)})
	must.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		inf.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	time.Sleep(300 * time.Millisecond)
	must.Eq(t, 2, b.Calls("ListVariables"))
	must.Eq(t, 2, b.Calls("Stream"))

	putWidget(b, "default", "b", `{}`)
	waitFor(t, "event after the listing", func() bool { return len(inf.List()) == 2 })
	must.Eq(t, 2, b.Calls("ListVariables"))
}

// busyEvents has a new event before each subscription, and only that one is left
// in the buffer.
type busyEvents struct{ *fake.Backend }

func (e *busyEvents) Stream(ctx context.Context, namespace string, topics map[api.Topic][]string, index uint64, exact bool) (<-chan *api.Events, error) {
	for range 2 {
		e.Publish(api.Event{Topic: api.TopicVariables, Type: "Other", Key: "other", Namespace: "default"})
	}
	e.TruncateEvents(e.Index())
	return e.Backend.Stream(ctx, namespace, topics, index, exact)
}

// Servers that go on answering 410 Gone are asked less and less often.
func TestInformer_GoneAgainAndAgain(t *testing.T) {
	b := fake.New()
	putWidget(b, "default", "a", `{}`)
	events := &goneEvents{}
	inf, err := controller.NewInformer(widgetKind, b, events, controller.InformerOptions{Logger: testLogger(t)})
	must.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	inf.Run(ctx)
	// At once, at once again without an index, and after 1 s. A listing follows
	// only when a subscription stands.
	must.Eq(t, 3, events.calls.Load())
	must.Eq(t, 1, b.Calls("ListVariables"))
}

// goneEvents refuses every subscription with 410 Gone.
type goneEvents struct{ calls atomic.Int64 }

func (g *goneEvents) Stream(context.Context, string, map[api.Topic][]string, uint64, bool) (<-chan *api.Events, error) {
	g.calls.Add(1)
	return nil, fmt.Errorf("%w: test", api.ErrEventIndexGone)
}

// The same with a real agent: the event log of an object has more events than the
// buffer of the server, and the object itself does not change.
func TestIntegration_WatchOfQuietObjects(t *testing.T) {
	client := startAgent(t, 100)
	registerWidgetKind(t, client)
	backend := &countingBackend{Backend: controller.NewBackend(client)}
	applyWidgetAPI(t, client, "a", map[string]any{"size": 1})
	ctx, cancel := context.WithCancel(t.Context())
	for i := range 150 {
		must.NoError(t, backend.RecordObjectEvents(ctx, widgetKind, "default", "a", []*api.ObjectEvent{{Reason: "R", Message: fmt.Sprint(i)}}))
	}

	inf, err := controller.NewNativeInformer(widgetKind, backend, backend, controller.InformerOptions{Logger: testLogger(t)})
	must.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		inf.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	time.Sleep(2 * time.Second)
	t.Logf("%d listings, %d refused subscriptions", backend.lists.Load(), backend.gone.Load())
	// Two and one, and one more of each when the event at which the new
	// subscription started left the buffer at that moment.
	must.LessEq(t, 3, backend.lists.Load())
	must.LessEq(t, 2, backend.gone.Load())

	applyWidgetAPI(t, client, "b", map[string]any{"size": 1})
	waitForLong(t, "event after the listing", func() bool { return len(inf.List()) == 2 })
	must.LessEq(t, 3, backend.lists.Load())
}

// countingBackend counts the listings of native objects and the subscriptions
// that the server refused with 410 Gone.
type countingBackend struct {
	controller.Backend
	lists, gone atomic.Int64
}

func (c *countingBackend) ListObjects(ctx context.Context, kind controller.Kind, namespace string, waitIndex uint64) ([]*api.CustomObject, uint64, error) {
	c.lists.Add(1)
	return c.Backend.ListObjects(ctx, kind, namespace, waitIndex)
}

func (c *countingBackend) Stream(ctx context.Context, namespace string, topics map[api.Topic][]string, index uint64, exact bool) (<-chan *api.Events, error) {
	ch, err := c.Backend.Stream(ctx, namespace, topics, index, exact)
	if errors.Is(err, api.ErrEventIndexGone) {
		c.gone.Add(1)
	}
	return ch, err
}
