// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The changes of the Consul KV of the bus are visible with the Variables
// read rule of the key: a subscription needs a Variables rule in the
// namespace, every event is checked against the path of its key.
func TestTopicConsulKV_ACL(t *testing.T) {
	ci.Parallel(t)

	sub := func(ns string) *SubscribeRequest {
		return &SubscribeRequest{
			Namespace: ns,
			Topics:    map[structs.Topic][]string{structs.TopicConsulKV: {"*"}},
		}
	}
	event := func(ns, path, key string) structs.Event {
		return structs.Event{
			Topic: structs.TopicConsulKV, Type: structs.TypeConsulKVKeySet, Key: key, Namespace: ns,
			FilterKeys: []string{path},
			Payload: &structs.ConsulKVEvent{ConsulKV: &structs.ConsulKVChange{
				Namespace: ns, Path: path, Key: key, Revision: 3,
			}},
		}
	}

	app := compileTestACL(t, `namespace "default" { variables {
  path "consul/kv/app/*" { capabilities = ["read"] }
  path "consul/kv/app/secret" { capabilities = ["deny"] }
} }`)
	listOnly := compileTestACL(t, `namespace "default" { variables { path "consul/kv/*" { capabilities = ["list"] } } }`)
	jobs := compileTestACL(t, `namespace "default" { policy = "read" }`)
	other := compileTestACL(t, `namespace "other" { variables { path "*" { capabilities = ["read"] } } }`)
	management, err := acl.NewACL(true, nil)
	must.NoError(t, err)

	must.True(t, aclAllowsSubscription(nil, sub("default")))
	must.True(t, aclAllowsSubscription(management, sub("default")))
	must.True(t, aclAllowsSubscription(app, sub("default")))
	must.True(t, aclAllowsSubscription(listOnly, sub("default")))
	must.True(t, aclAllowsSubscription(app, sub("*")))
	must.False(t, aclAllowsSubscription(jobs, sub("default")))
	must.False(t, aclAllowsSubscription(other, sub("default")))

	events := []structs.Event{
		event("default", "consul/kv", "app/config"),
		event("default", "consul/kv", "app/secret"),
		event("default", "consul/kv", "db/password"),
		event("default", "other/kv", "app/config"),
		event("other", "consul/kv", "app/config"),
	}
	must.Eq(t, []structs.Event{events[0]}, authorizeEvents(app, events))
	// List lets a token see the keys of a listing, not their changes.
	must.SliceEmpty(t, authorizeEvents(listOnly, events))
	must.Eq(t, []structs.Event{events[4]}, authorizeEvents(other, events))
	must.Eq(t, events, authorizeEvents(management, events))

	// A key with characters the Variables path escapes is checked on its
	// escaped path.
	dotted := compileTestACL(t, `namespace "default" { variables { path "consul/kv/app/config~2Ejson" { capabilities = ["read"] } } }`)
	must.Len(t, 1, authorizeEvents(dotted, []structs.Event{event("default", "consul/kv", "app/config.json")}))
}
