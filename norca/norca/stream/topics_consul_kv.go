// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func init() {
	// The changes of the Consul KV of the bus are visible to whoever may
	// read the key through the Consul-compatible API: the Variables read
	// capability on the Variables path of the key (consulkv.ACLPath) in its
	// namespace, the rule the ConsulKV endpoint applies. A subscription
	// needs a Variables rule in the namespace; every event is checked on its
	// own, so a deny rule on a key holds. The subscription keys are the keys
	// of the KV or the Variables paths of the key spaces (the filter key).
	topicPolicies[structs.TopicConsulKV] = topicPolicy{
		allowSubscribe: func(aclObj *acl.ACL, namespace string, _ []string) bool {
			return aclObj == nil || aclObj.AllowVariableSearch(namespace)
		},
		allowEvent: allowConsulKVEvent,
	}
}

// allowConsulKVEvent requires the Variables read capability on the
// Variables path of the changed key in its namespace.
func allowConsulKVEvent(aclObj *acl.ACL, event *structs.Event) bool {
	if aclObj == nil {
		return true
	}
	payload, ok := event.Payload.(*structs.ConsulKVEvent)
	if !ok || payload.ConsulKV == nil {
		return false
	}
	change := payload.ConsulKV
	return aclObj.AllowVariableOperation(event.Namespace, consulkv.ACLPath(change.Path, change.Key),
		acl.VariablesCapabilityRead, nil)
}
