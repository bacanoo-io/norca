// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func init() {
	// The CAs of the trust bundle are public, as through the MTLS.Roots
	// endpoint, and their events carry no key: every subscriber that can
	// authenticate sees them.
	topicPolicies[structs.TopicMTLSRoot] = topicPolicy{
		allowSubscribe: func(*acl.ACL, string, []string) bool { return true },
	}

	// The link CA of the region is for those who may read its status
	// (operator read). Its events carry no key either.
	topicPolicies[structs.TopicMTLSLinkCA] = topicPolicy{
		allowSubscribe: func(aclObj *acl.ACL, _ string, _ []string) bool {
			return aclObj.AllowOperatorRead()
		},
	}
}
