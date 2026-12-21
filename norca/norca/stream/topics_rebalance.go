// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func init() {
	// The decisions of the rebalancer are about nodes: they are visible to
	// everyone who may read the nodes, as the Node topic is.
	topicPolicies[structs.TopicRebalance] = topicPolicy{
		allowSubscribe: func(aclObj *acl.ACL, _ string, _ []string) bool {
			return aclObj.AllowNodeRead()
		},
	}
}
