// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The writes of the Consul KV kept in the bucket of the system bus are no
// Raft writes, so no change of the state store publishes their events: the
// server that writes a key publishes the event of the write in its event
// broker, as the drift of a CSI volume is published (publishVolumeDrift).
// The writes of the ConsulKV endpoint, of a release (which goes through the
// endpoint), of a restore and of a migration run on the leader; a
// subscription to the topic is served by the leader (leaderEventTopics).
// The event never carries the value of the key.

// publishConsulKVEvent publishes the event of a written (KeySet) or deleted
// (KeyDeleted) key of the Consul KV of the bus: the key under the Variables
// path path in namespace, and the revision of the change.
func (s *Server) publishConsulKVEvent(typ, namespace, path, key string, revision uint64) {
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
		Events: []structs.Event{consulKVEvent(typ, namespace, path, key, revision, index)},
	})
}

// consulKVEvent builds the event of a change of a key.
func consulKVEvent(typ, namespace, path, key string, revision, index uint64) structs.Event {
	return structs.Event{
		Topic:      structs.TopicConsulKV,
		Type:       typ,
		Key:        key,
		Namespace:  namespace,
		FilterKeys: []string{path},
		Index:      index,
		Payload: &structs.ConsulKVEvent{ConsulKV: &structs.ConsulKVChange{
			Namespace: namespace, Path: path, Key: key, Revision: revision,
		}},
	}
}

// publishConsulKVNATSEvent publishes the event of a write of the NATS key
// natsKey of the bucket ("<namespace>.<path>.<key>"), as the restore and the
// migration write them. A key that is not one of the bucket of the bus
// publishes nothing.
func (s *Server) publishConsulKVNATSEvent(typ, natsKey string, revision uint64) {
	namespace, path, key, err := consulkv.SplitScopedKey(natsKey)
	if err != nil {
		return
	}
	s.publishConsulKVEvent(typ, namespace, path, key, revision)
}

// leaderEventTopics are the topics whose events only the leader publishes,
// because they are not written to Raft: the audit records of the secret
// store, the changes of the Consul KV of the bus, and the changes of the
// pointer of the federation and the moves of its origin. A subscription that
// asks for one of them is served by the leader.
var leaderEventTopics = []structs.Topic{structs.TopicSecretAccess, structs.TopicConsulKV, structs.TopicFederation}

// wantsLeaderEventTopic reports whether a subscription asks for a topic
// that only the leader publishes (leaderEventTopics).
func wantsLeaderEventTopic(topics map[structs.Topic][]string) bool {
	for _, t := range leaderEventTopics {
		if _, ok := topics[t]; ok {
			return true
		}
	}
	return false
}
