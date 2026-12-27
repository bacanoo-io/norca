// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func init() {
	// The events of the jobs and of what runs for them are visible to
	// everyone who may read the jobs of their namespace.
	for _, topic := range []structs.Topic{
		structs.TopicDeployment,
		structs.TopicEvaluation,
		structs.TopicAllocation,
		structs.TopicJob,
		structs.TopicService,
	} {
		topicPolicies[topic] = topicPolicy{
			allowSubscribe: func(aclObj *acl.ACL, namespace string, _ []string) bool {
				return aclObj.AllowNsOp(namespace, acl.NamespaceCapabilityReadJob)
			},
		}
	}

	topicPolicies[structs.TopicNode] = topicPolicy{
		allowSubscribe: func(aclObj *acl.ACL, _ string, _ []string) bool {
			return aclObj.AllowNodeRead()
		},
	}
	topicPolicies[structs.TopicQuota] = topicPolicy{
		allowSubscribe: func(aclObj *acl.ACL, _ string, _ []string) bool {
			return aclObj.AllowQuotaRead()
		},
	}
	topicPolicies[structs.TopicAdmissionPolicy] = topicPolicy{
		allowSubscribe: func(aclObj *acl.ACL, _ string, _ []string) bool {
			return aclObj.AllowAdmissionRead()
		},
	}
	// The node pools have no entry, so they need a management token: the
	// events are not filtered by the pools a token may read.
}
