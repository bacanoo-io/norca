// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package acl

// PolicyPublish is the federation policy that allows publishing a
// configuration package. It includes reading.
const PolicyPublish = "publish"

// FederationPolicy is the ACL rule for the federation of regions:
//
//	federation {
//	  policy = "read" # or "publish", "deny"
//	}
//
// It is an operator-level rule that is not scoped to a namespace.
type FederationPolicy struct {
	Policy string
}

func (p *FederationPolicy) isValid() bool {
	switch p.Policy {
	case PolicyDeny, PolicyRead, PolicyPublish:
		return true
	default:
		return false
	}
}

// maxFederationPrivilege merges two federation policies: deny wins, then
// publish, then read. An empty policy yields to any other.
func maxFederationPrivilege(a, b string) string {
	if a == PolicyDeny || b == PolicyDeny {
		return PolicyDeny
	}
	if a == PolicyPublish || b == PolicyPublish {
		return PolicyPublish
	}
	if a == PolicyRead || b == PolicyRead {
		return PolicyRead
	}
	return ""
}

// AllowFederationRead checks if the federation state (the current pointer, the
// history and the package of a pair) may be read.
func (a *ACL) AllowFederationRead() bool {
	switch {
	// ACL is nil only if ACLs are disabled
	case a == nil:
		return true
	case a.management:
		return true
	case a.federation == PolicyPublish:
		return true
	case a.federation == PolicyRead:
		return true
	default:
		return false
	}
}

// AllowFederationPublish checks if a configuration package may be published.
func (a *ACL) AllowFederationPublish() bool {
	switch {
	// ACL is nil only if ACLs are disabled
	case a == nil:
		return true
	case a.management:
		return true
	case a.federation == PolicyPublish:
		return true
	default:
		return false
	}
}
