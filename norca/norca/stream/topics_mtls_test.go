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

// TestTopicMTLSLinkCA_ACL checks that the events of the link CA are for those
// who may read its status: operator read.
func TestTopicMTLSLinkCA_ACL(t *testing.T) {
	ci.Parallel(t)

	operatorRead := compileTestACL(t, `operator { policy = "read" }`)
	operatorWrite := compileTestACL(t, `operator { policy = "write" }`)
	nodeRead := compileTestACL(t, `node { policy = "read" }`)
	nsWrite := compileTestACL(t, mock.NamespacePolicy("*", "write", nil))

	sub := &SubscribeRequest{
		Namespace: "default",
		Topics:    map[structs.Topic][]string{structs.TopicMTLSLinkCA: {"*"}},
	}
	must.True(t, aclAllowsSubscription(nil, sub))
	must.True(t, aclAllowsSubscription(operatorRead, sub))
	must.True(t, aclAllowsSubscription(operatorWrite, sub))
	must.False(t, aclAllowsSubscription(nodeRead, sub))
	must.False(t, aclAllowsSubscription(nsWrite, sub))
}
