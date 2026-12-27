// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// An event that is larger than a message of the bus does not hold up the events
// after it, neither of its own stream nor of the admin events. A message with its
// metadata and the reason takes its place.
func TestBusEvents_TooLarge(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		c.NumSchedulers = 0
		c.Bus.MaxPayload = 32 << 10
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := busJS(t, s)
	put := func(index uint64, id string, size int) {
		job := mock.Job()
		job.ID = id
		job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${meta.x}", RTarget: strings.Repeat("a", size), Operand: "!="})
		must.NoError(t, s.State().UpsertJob(structs.JobRegisterRequestType, index, nil, job))
	}

	put(1000, "before", 10)
	lastJobEvent(t, js, "before")
	put(1001, "large", 64<<10)
	put(1002, "after", 10)
	policy := mock.ACLPolicy()
	must.NoError(t, s.State().UpsertACLPolicies(structs.ACLPolicyUpsertRequestType, 1003, []*structs.ACLPolicy{policy}))

	lastJobEvent(t, js, "after")
	waitBus(t, func() (bool, error) {
		admin, err := js.Stream(t.Context(), bus.AdminEventStreamName("global"))
		if err != nil {
			return false, err
		}
		_, err = admin.GetLastMsgForSubject(t.Context(), "norca.admin.global._.ACLPolicy")
		return err == nil, err
	})

	stream, err := js.Stream(t.Context(), bus.EventStreamName("global"))
	must.NoError(t, err)
	var large []*jetstream.RawStreamMsg
	for seq := stream.CachedInfo().State.FirstSeq; seq <= stream.CachedInfo().State.LastSeq; seq++ {
		msg, err := stream.GetMsg(t.Context(), seq)
		must.NoError(t, err)
		if msg.Header.Get(bus.HeaderKey) == "large" {
			large = append(large, msg)
		} else {
			must.Eq(t, "", msg.Header.Get(bus.HeaderOmitted))
		}
	}
	must.Len(t, 1, large)
	must.Eq(t, "norca.global.default.Job", large[0].Subject)
	must.Eq(t, bus.OmittedTooLarge, large[0].Header.Get(bus.HeaderOmitted))
	must.Eq(t, "1001", large[0].Header.Get(bus.HeaderIndex))
	var got struct {
		Region, Topic, Type, Key, Namespace string
		Index                               uint64
		Payload                             map[string]bus.OmittedPayload
	}
	must.NoError(t, json.Unmarshal(large[0].Data, &got))
	must.Eq(t, "global", got.Region)
	must.Eq(t, "Job", got.Topic)
	must.Eq(t, "large", got.Key)
	must.Eq(t, "default", got.Namespace)
	must.Eq(t, 1001, got.Index)
	must.Eq(t, bus.OmittedTooLarge, got.Payload["Omitted"].Reason)
	must.Greater(t, 64<<10, got.Payload["Omitted"].Size)
}

// A refusal by the stream, not by the connection, is about one message too. When
// the stream takes nothing at all, the batch fails and is tried again.
func TestBusEvents_RefusedByStream(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := busJS(t, s)
	waitBus(t, func() (bool, error) {
		_, err := js.CreateStream(t.Context(), jetstream.StreamConfig{Name: "SMALL", Subjects: []string{"small.>"}, MaxMsgSize: 2 << 10})
		return err == nil, err
	})
	event := func(index uint64, key string, size int) structs.Event {
		return structs.Event{Index: index, Topic: structs.TopicJob, Type: "Test", Namespace: "default", Key: key,
			Payload: map[string]string{"Text": strings.Repeat("a", size)}}
	}
	messages := func() uint64 {
		stream, err := js.Stream(t.Context(), "SMALL")
		must.NoError(t, err)
		return stream.CachedInfo().State.Msgs
	}

	batch := &structs.Events{Index: 7, Events: []structs.Event{event(7, "a", 10), event(7, "b", 4<<10), event(7, "c", 10)}}
	must.NoError(t, s.publishEventBatch(t.Context(), js, "small", batch, nil))
	must.Eq(t, 3, messages())
	stream, err := js.Stream(t.Context(), "SMALL")
	must.NoError(t, err)
	_, stored, found, err := bus.LastEvents(t.Context(), stream)
	must.NoError(t, err)
	must.True(t, found)
	must.SliceEmpty(t, s.busEvents(batch, stored))

	// A stream that takes no message: the event is not given up.
	_, err = js.UpdateStream(t.Context(), jetstream.StreamConfig{Name: "SMALL", Subjects: []string{"small.>"}, MaxMsgSize: 10})
	must.NoError(t, err)
	must.Error(t, s.publishEventBatch(t.Context(), js, "small", &structs.Events{Index: 8, Events: []structs.Event{event(8, "a", 10)}}, nil))
	must.Eq(t, 3, messages())
}
