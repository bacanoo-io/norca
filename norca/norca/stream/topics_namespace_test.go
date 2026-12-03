// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestTopicNamespace_ACL(t *testing.T) {
	ci.Parallel(t)

	sub := func(ns string) *SubscribeRequest {
		return &SubscribeRequest{
			Namespace: ns,
			Topics:    map[structs.Topic][]string{structs.TopicNamespace: {"*"}},
		}
	}
	event := func(ns string) structs.Event {
		return structs.Event{Topic: structs.TopicNamespace, Type: structs.TypeNamespaceUpserted, Key: ns, Namespace: ns}
	}

	// Any capability in a namespace lets a token read it, as the namespace
	// API decides (acl.ACL.AllowNamespace).
	readJob := compileTestACL(t, mock.NamespacePolicy("default", "", []string{acl.NamespaceCapabilityReadJob}))
	listVolumes := compileTestACL(t, mock.NamespacePolicy("prod", "", []string{acl.NamespaceCapabilityCSIListVolume}))
	denied := compileTestACL(t, mock.NamespacePolicy("default", "deny", nil))
	operatorRead := compileTestACL(t, `operator { policy = "read" }`)
	management, err := acl.NewACL(true, nil)
	must.NoError(t, err)

	must.True(t, aclAllowsSubscription(nil, sub("prod")))
	must.True(t, aclAllowsSubscription(management, sub("prod")))
	must.True(t, aclAllowsSubscription(readJob, sub("default")))
	must.False(t, aclAllowsSubscription(readJob, sub("prod")))
	must.True(t, aclAllowsSubscription(listVolumes, sub("prod")))
	must.False(t, aclAllowsSubscription(denied, sub("default")))
	// Operator read does not let a token read namespaces.
	must.False(t, aclAllowsSubscription(operatorRead, sub("default")))

	// All namespaces: allowed with a capability in one of them, and every
	// event is checked against its own namespace.
	must.True(t, aclAllowsSubscription(readJob, sub("*")))
	must.False(t, aclAllowsSubscription(operatorRead, sub("*")))
	events := []structs.Event{event("default"), event("prod"), event("dev")}
	must.Eq(t, []structs.Event{event("default")}, authorizeEvents(readJob, events))
	must.Eq(t, []structs.Event{event("prod")}, authorizeEvents(listVolumes, events))
	must.Eq(t, events, authorizeEvents(management, events))
}
