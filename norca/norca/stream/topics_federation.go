// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func init() {
	// The changes of the pointer of the federation and the moves of its
	// origin are visible to everyone who may read the federation (federation
	// read or publish). The events are in no namespace. Every event is
	// checked on its own as well.
	topicPolicies[structs.TopicFederation] = topicPolicy{
		allowSubscribe: func(aclObj *acl.ACL, _ string, _ []string) bool {
			return aclObj.AllowFederationRead()
		},
		allowEvent: func(aclObj *acl.ACL, _ *structs.Event) bool {
			return aclObj.AllowFederationRead()
		},
	}
}
