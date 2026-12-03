// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// A subscription to the ConsulKV topic is served by the leader, as one to
// the audit records of the secret store: only the leader publishes them.
func TestWantsLeaderEventTopic(t *testing.T) {
	ci.Parallel(t)
	must.True(t, wantsLeaderEventTopic(map[structs.Topic][]string{structs.TopicConsulKV: {"*"}}))
	must.True(t, wantsLeaderEventTopic(map[structs.Topic][]string{structs.TopicJob: {"*"}, structs.TopicSecretAccess: {"*"}}))
	must.False(t, wantsLeaderEventTopic(map[structs.Topic][]string{structs.TopicVariables: {"*"}}))
	must.False(t, wantsLeaderEventTopic(map[structs.Topic][]string{structs.TopicAll: {"*"}}))
}

// Two changes of a key at one Raft index are two messages of the event
// stream of the bus, and two keys of the same name in two key spaces too:
// the deduplication ID of an event holds the path and the revision.
func TestConsulKVEvent_BusDeduplication(t *testing.T) {
	ci.Parallel(t)
	id := func(path string, revision uint64) string {
		ev := consulKVEvent(structs.TypeConsulKVKeySet, "default", path, "app/x", revision, 7)
		return bus.EventMsgID("global", &bus.Event{
			Index: ev.Index, Topic: string(ev.Topic), Type: ev.Type, Namespace: ev.Namespace, Key: ev.Key,
			Unique: busEventUnique(&ev),
		})
	}
	must.NotEq(t, id("consul/kv", 1), id("consul/kv", 2))
	must.NotEq(t, id("consul/kv", 1), id("other/kv", 1))
	must.Eq(t, id("consul/kv", 1), id("consul/kv", 1))

	// A normal topic of the bus: whoever may read the event stream of the
	// namespace on the bus sees the keys, never the values.
	ev := consulKVEvent(structs.TypeConsulKVKeyDeleted, "default", "consul/kv", "app/x", 4, 7)
	must.False(t, busAdminEvent(&ev))
}
