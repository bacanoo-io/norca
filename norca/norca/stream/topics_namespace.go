// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func init() {
	// The changes of a namespace are visible to everyone who may read it
	// through the namespace API: a token with any capability in the
	// namespace (acl.ACL.AllowNamespace, which the namespace list and read
	// endpoints check), or a management token. The event of a namespace is
	// in that namespace; a subscription to all namespaces ("*") needs a
	// capability in one of them and gets the events of those it may read.
	topicPolicies[structs.TopicNamespace] = topicPolicy{
		allowSubscribe: func(aclObj *acl.ACL, namespace string, _ []string) bool {
			return aclObj.AllowNamespace(namespace)
		},
		allowEvent: func(aclObj *acl.ACL, event *structs.Event) bool {
			return aclObj.AllowNamespace(event.Namespace)
		},
	}
}
