// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestTopicFederation_ACL(t *testing.T) {
	ci.Parallel(t)

	read := compileTestACL(t, `federation { policy = "read" }`)
	publish := compileTestACL(t, `federation { policy = "publish" }`)
	deny := compileTestACL(t, `federation { policy = "deny" }`)
	operator := compileTestACL(t, `operator { policy = "write" }`)
	nsWrite := compileTestACL(t, mock.NamespacePolicy("*", "write", nil))

	sub := &SubscribeRequest{
		Namespace: "default",
		Topics:    map[structs.Topic][]string{structs.TopicFederation: {"*"}},
	}
	must.True(t, aclAllowsSubscription(nil, sub))
	must.True(t, aclAllowsSubscription(read, sub))
	must.True(t, aclAllowsSubscription(publish, sub))
	must.False(t, aclAllowsSubscription(deny, sub))
	must.False(t, aclAllowsSubscription(operator, sub))
	must.False(t, aclAllowsSubscription(nsWrite, sub))

	// Every event is checked on its own as well.
	events := []structs.Event{{Topic: structs.TopicFederation, Key: "us", Type: structs.TypeFederationOriginPromoted}}
	must.Eq(t, events, authorizeEvents(read, events))
	must.SliceEmpty(t, authorizeEvents(deny, events))
	must.SliceEmpty(t, authorizeEvents(operator, events))
}
