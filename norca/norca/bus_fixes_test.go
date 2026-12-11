// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// TestBusEvents_HalfBatch checks what the publisher finds and does when the
// stream ends in the middle of the events of one Raft index (a batch whose
// acknowledgements were lost, a leader change): it continues with that
// index and publishes the events of it the stream does not have. It used to
// continue after the index, and the rest of the batch was never published.
func TestBusEvents_HalfBatch(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	js := busJS(t, s1)
	ctx := t.Context()

	// The stream of the server's publisher is left alone: the test keeps
	// one of its own with the same headers.
	_, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "HALF", Subjects: []string{"halfbatch.>"}})
	must.NoError(t, err)
	stream, err := js.Stream(ctx, "HALF")
	must.NoError(t, err)

	_, _, found, err := bus.LastEvents(ctx, stream)
	must.NoError(t, err)
	must.False(t, found)

	event := func(index uint64, key string) *bus.Event {
		return &bus.Event{Index: index, Topic: "Job", Type: "JobRegistered", Namespace: "default", Key: key, JSON: []byte(`{}`)}
	}
	publish := func(ev *bus.Event) {
		_, err := js.PublishMsg(ctx, bus.EventMessage("halfbatch", "global", ev))
		must.NoError(t, err)
	}
	// Index 10 complete, a gap marker, then two of the three events of 11.
	publish(event(10, "a"))
	publish(event(10, "b"))
	_, err = js.PublishMsg(ctx, bus.GapMessage("halfbatch", "global", 11, "test", time.Now()))
	must.NoError(t, err)
	publish(event(11, "a"))
	publish(event(11, "b"))

	index, stored, found, err := bus.LastEvents(ctx, stream)
	must.NoError(t, err)
	must.True(t, found)
	must.Eq(t, 11, index)
	must.MapLen(t, 2, stored)
	must.True(t, stored[bus.EventMsgID("global", event(11, "a"))])
	must.True(t, stored[bus.EventMsgID("global", event(11, "b"))])
	must.False(t, stored[bus.EventMsgID("global", event(10, "a"))])

	// The batch of index 11 again, as the broker gives it: only the third
	// event is published.
	batch := &structs.Events{Index: 11, Events: []structs.Event{
		{Index: 11, Topic: "Job", Type: "JobRegistered", Namespace: "default", Key: "a"},
		{Index: 11, Topic: "Job", Type: "JobRegistered", Namespace: "default", Key: "b"},
		{Index: 11, Topic: "Job", Type: "JobRegistered", Namespace: "default", Key: "c"},
	}}
	msgs := s1.busEventMessages("halfbatch", batch, stored)
	must.Len(t, 1, msgs)
	must.Eq(t, bus.EventMsgID("global", event(11, "c")), msgs[0].Header.Get(bus.HeaderMsgID))
	must.Len(t, 3, s1.busEventMessages("halfbatch", batch, nil))

	// The index helper of before still names the newest index.
	last, found, err := bus.LastEventIndex(ctx, stream)
	must.NoError(t, err)
	must.True(t, found)
	must.Eq(t, 11, last)
}

// TestBus_CheckSubjects checks the region names and subject prefixes whose
// streams would share subjects.
func TestBus_CheckSubjects(t *testing.T) {
	ci.Parallel(t)

	for _, ok := range [][2]string{
		{"norca", "global"}, {"norca", "eu-west"}, {"events", "telemetry"}, {"norca", "telemetry-eu"},
		{"events", "rigger"}, {"norca", "rigger-eu"},
	} {
		must.NoError(t, bus.CheckSubjects(ok[0], ok[1]), must.Sprint(ok))
	}
	for _, bad := range [][2]string{
		{"norca", "telemetry"},        // norca.telemetry.> and norca.telemetry.telemetry.*
		{"norca.telemetry", "global"}, // norca.telemetry.global.> and norca.telemetry.global.*
		{"norca", "rigger"},           // norca.rigger.> and norca.rigger.oplog.rigger.*
		{"norca.rigger.oplog", "eu"},  // norca.rigger.oplog.eu.> and norca.rigger.oplog.eu.*
		// Only the subject of the reported values collides: the events are on
		// norca.telemetry.reported.reported.> and the reported values on
		// norca.telemetry.reported.reported.*.
		{"norca.telemetry.reported", "reported"},
	} {
		must.Error(t, bus.CheckSubjects(bad[0], bad[1]), must.Sprint(bad))
	}

	// A server with such a region name does not start its bus.
	_, stop, err := TestServerErr(t, func(c *Config) {
		enableBus(t)(c)
		c.Region = "telemetry"
	})
	if stop != nil {
		defer stop()
	}
	must.ErrorContains(t, err, "would share subjects")
}

// TestBusKV_SizeLimit checks the size limit of the bucket of the Consul KV:
// a write beyond it fails with an error that names the setting, the keys
// that are there stay, and the limit of a bucket follows the configuration.
func TestBusKV_SizeLimit(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		c.Bus.ConsulKVMaxBytes = 256 << 10
	})
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	c := &consulKVTest{t: t, srv: s1}
	c.waitBucket("")

	js := busJS(t, s1)
	stream, err := js.Stream(t.Context(), "KV_"+bus.ConsulKVBucket)
	must.NoError(t, err)
	must.Eq(t, 256<<10, stream.CachedInfo().Config.MaxBytes)

	value := string(make([]byte, 60<<10))
	var failed error
	written := 0
	for i := 0; i < 10 && failed == nil; i++ {
		_, failed = c.put("", "default", "big/"+string(rune('a'+i)), value, nil)
		if failed == nil {
			written++
		}
	}
	must.Positive(t, written)
	must.Error(t, failed)
	t.Logf("the error of a write into the full bucket: %v", failed)
	must.ErrorContains(t, failed, "bus.consul_kv_max_bytes")

	// What was written is still there.
	resp, err := c.get("", "default", "big/", true, 0)
	must.NoError(t, err)
	must.Len(t, written, resp.Entries)

	// A raised limit reaches the bucket (the leader checks it every ten
	// seconds).
	s1.config.Bus.ConsulKVMaxBytes = 1 << 20
	must.NoError(t, s1.ensureConsulKVBucket(t.Context(), js))
	stream, err = js.Stream(t.Context(), "KV_"+bus.ConsulKVBucket)
	must.NoError(t, err)
	must.Eq(t, 1<<20, stream.CachedInfo().Config.MaxBytes)
	_, err = c.put("", "default", "big/more", value, nil)
	must.NoError(t, err)
}
