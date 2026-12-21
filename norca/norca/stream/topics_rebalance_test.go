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

// TestTopicRebalance_ACL checks that the decisions of the rebalancer are
// readable with node:read, and not with the rights on the jobs of a
// namespace.
func TestTopicRebalance_ACL(t *testing.T) {
	ci.Parallel(t)

	newACL := func(rules string) *acl.ACL {
		policy, err := acl.Parse(rules)
		must.NoError(t, err)
		aclObj, err := acl.NewACL(false, []*acl.Policy{policy})
		must.NoError(t, err)
		return aclObj
	}
	sub := &SubscribeRequest{
		Namespace: "*",
		Topics:    map[structs.Topic][]string{structs.TopicRebalance: {"*"}},
	}

	nodeRead := newACL(`node { policy = "read" }`)
	namespaceRead := newACL(`namespace "*" { policy = "read" }`)

	must.True(t, aclAllowsSubscription(nodeRead, sub))
	must.False(t, aclAllowsSubscription(namespaceRead, sub))
	must.True(t, aclAllowsSubscription(acl.ManagementACL, sub))
	must.True(t, aclAllowsSubscription(nil, sub))
}
