// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func init() {
	// The records of the stacks of Rigger are visible to everyone who may
	// plan the stacks of the namespace: read on its releases, as the check
	// of the stacks asks (Rigger.StackCheck). A subscription to all
	// namespaces needs that read in one of them and gets the events of
	// those it has it in.
	topicPolicies[structs.TopicRiggerStack] = topicPolicy{
		allowSubscribe: func(aclObj *acl.ACL, namespace string, _ []string) bool {
			if aclObj == nil {
				return true
			}
			if namespace == structs.AllNamespacesSentinel {
				return aclObj.AllowObjectOperationInAnyNamespace(structs.ReleaseKindRef, acl.ObjectCapabilityRead)
			}
			return aclObj.AllowObjectOperation(namespace, structs.ReleaseKindRef, acl.ObjectCapabilityRead)
		},
		allowEvent: func(aclObj *acl.ACL, event *structs.Event) bool {
			return aclObj == nil || aclObj.AllowObjectOperation(event.Namespace, structs.ReleaseKindRef, acl.ObjectCapabilityRead)
		},
	}
}
