// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package acl

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestFederationACL(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		rules   []string
		read    bool
		publish bool
	}{
		{"read", []string{`federation { policy = "read" }`}, true, false},
		{"publish", []string{`federation { policy = "publish" }`}, true, true},
		{"deny", []string{`federation { policy = "deny" }`}, false, false},
		{"read and deny", []string{`federation { policy = "read" }`, `federation { policy = "deny" }`}, false, false},
		{"publish and deny", []string{`federation { policy = "publish" }`, `federation { policy = "deny" }`}, false, false},
		{"read and publish", []string{`federation { policy = "read" }`, `federation { policy = "publish" }`}, true, true},
		{"other block only", []string{`operator { policy = "write" }`}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var policies []*Policy
			for _, r := range tc.rules {
				p, err := Parse(r)
				must.NoError(t, err)
				policies = append(policies, p)
			}
			a, err := NewACL(false, policies)
			must.NoError(t, err)
			must.Eq(t, tc.read, a.AllowFederationRead())
			must.Eq(t, tc.publish, a.AllowFederationPublish())
		})
	}

	// Management and disabled ACLs allow both.
	must.True(t, ManagementACL.AllowFederationRead())
	must.True(t, ManagementACL.AllowFederationPublish())
	var nilACL *ACL
	must.True(t, nilACL.AllowFederationRead())
	must.True(t, nilACL.AllowFederationPublish())

	// "write" is not a federation policy.
	_, err := Parse(`federation { policy = "write" }`)
	must.ErrorContains(t, err, "Invalid federation policy")

	// A policy of only a federation block is not empty.
	p, err := Parse(`federation { policy = "read" }`)
	must.NoError(t, err)
	must.False(t, p.IsEmpty())
}
