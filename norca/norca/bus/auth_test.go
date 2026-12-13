// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"testing"

	"github.com/shoenig/test/must"
)

// The kind of a grant, the kind of the connection and the account fit
// together: only a leaf node holds a leaf grant, and only in a reader
// account; only the server's own connections hold an internal grant.
func TestAuth_GrantShape(t *testing.T) {
	t.Parallel()

	reader := ReaderAccountPrefix + "reader"
	tests := []struct {
		name     string
		leaf     bool
		internal bool
		grant    Grant
		ok       bool
	}{
		// Allowed.
		{name: "leaf reader", leaf: true, grant: Grant{Kind: KindLeaf, Name: "r", Account: reader}, ok: true},
		{name: "token in NORCA", grant: Grant{Kind: KindToken, Name: "t"}, ok: true},
		{name: "token reader", grant: Grant{Kind: KindToken, Name: "t", Account: reader}, ok: true},
		{name: "node", grant: Grant{Kind: KindNode, Name: "n1"}, ok: true},
		{name: "workload", grant: Grant{Kind: KindWorkload, Name: "a/t"}, ok: true},
		{name: "server", internal: true, grant: Grant{Kind: KindInternal, Name: "server", All: true}, ok: true},

		// Refused: the kind of the connection.
		{name: "client with a leaf grant", grant: Grant{Kind: KindLeaf, Name: "r", Account: reader}},
		{name: "leaf with a token grant", leaf: true, grant: Grant{Kind: KindToken, Name: "t"}},
		{name: "internal grant from the authorizer", grant: Grant{Kind: KindInternal, Name: "server", All: true}},
		{name: "leaf with an internal grant", leaf: true, internal: true, grant: Grant{Kind: KindInternal, Name: "server"}},

		// Refused: the account.
		{name: "leaf reader in NORCA", leaf: true, grant: Grant{Kind: KindLeaf, Name: "r"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := grantShapeError(tt.leaf, tt.internal, &tt.grant)
			if tt.ok {
				must.NoError(t, err)
			} else {
				must.Error(t, err)
			}
		})
	}
}
