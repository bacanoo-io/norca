// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func init() {
	// The writes of the scheduler and of the autopilot configuration are
	// visible to everyone who may read them through the operator API
	// (operator read). Every event of the topics is about the region, so the
	// check of the subscription covers them all.
	allowOperatorRead := topicPolicy{
		allowSubscribe: func(aclObj *acl.ACL, _ string, _ []string) bool {
			return aclObj.AllowOperatorRead()
		},
	}
	topicPolicies[structs.TopicSchedulerConfig] = allowOperatorRead
	topicPolicies[structs.TopicAutopilotConfig] = allowOperatorRead
}
