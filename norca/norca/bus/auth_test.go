// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/nats-io/nats.go"
	"github.com/shoenig/test/must"
)

// The kind of a grant, the kind of the connection and the account fit
// together: a leaf node holds a leaf grant in a reader account or a
// federation link in FEDERATION, and no other connection gets into
// FEDERATION but the server's own federation connection.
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
		{name: "federation link", leaf: true, grant: Grant{Kind: KindFederation, Name: "us", Account: FederationAccountName}, ok: true},
		{name: "leaf reader", leaf: true, grant: Grant{Kind: KindLeaf, Name: "r", Account: reader}, ok: true},
		{name: "token in NORCA", grant: Grant{Kind: KindToken, Name: "t"}, ok: true},
		{name: "token reader", grant: Grant{Kind: KindToken, Name: "t", Account: reader}, ok: true},
		{name: "node", grant: Grant{Kind: KindNode, Name: "n1"}, ok: true},
		{name: "workload", grant: Grant{Kind: KindWorkload, Name: "a/t"}, ok: true},
		{name: "server", internal: true, grant: Grant{Kind: KindInternal, Name: "server", All: true}, ok: true},
		{
			name:     "server federation connection",
			internal: true,
			grant:    Grant{Kind: KindInternal, Name: "server-federation", All: true, Account: FederationAccountName},
			ok:       true,
		},

		// Refused: the kind of the connection.
		{name: "client with a federation grant", grant: Grant{Kind: KindFederation, Name: "us", Account: FederationAccountName}},
		{name: "client with a leaf grant", grant: Grant{Kind: KindLeaf, Name: "r", Account: reader}},
		{name: "leaf with a token grant", leaf: true, grant: Grant{Kind: KindToken, Name: "t"}},
		{name: "internal grant from the authorizer", grant: Grant{Kind: KindInternal, Name: "server", All: true}},
		{name: "leaf with an internal grant", leaf: true, internal: true, grant: Grant{Kind: KindInternal, Name: "server"}},

		// Refused: the account.
		{name: "federation link in NORCA", leaf: true, grant: Grant{Kind: KindFederation, Name: "us"}},
		{name: "federation link in a reader account", leaf: true, grant: Grant{Kind: KindFederation, Name: "us", Account: reader}},
		{name: "leaf reader in FEDERATION", leaf: true, grant: Grant{Kind: KindLeaf, Name: "r", Account: FederationAccountName}},
		{name: "leaf reader in NORCA", leaf: true, grant: Grant{Kind: KindLeaf, Name: "r"}},
		{name: "token in FEDERATION", grant: Grant{Kind: KindToken, Name: "t", All: true, Account: FederationAccountName}},
		{name: "node in FEDERATION", grant: Grant{Kind: KindNode, Name: "n1", Account: FederationAccountName}},
		{name: "workload in FEDERATION", grant: Grant{Kind: KindWorkload, Name: "a/t", Account: FederationAccountName}},
		{
			name:  "server federation grant from the authorizer",
			grant: Grant{Kind: KindInternal, Name: "server-federation", All: true, Account: FederationAccountName},
		},
		{
			name:     "server grant in FEDERATION",
			internal: true,
			grant:    Grant{Kind: KindInternal, Name: "server", All: true, Account: FederationAccountName},
		},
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

// A token whose grant names the account FEDERATION is refused; the server's
// own federation connection gets in.
func TestAuth_FederationAccountPinned(t *testing.T) {
	ci.Parallel(t)
	authz := newTestAuthz()
	authz.set("into-federation", &Grant{Kind: KindToken, Name: "into-federation", All: true, Account: FederationAccountName})
	s := startServer(t, federationTestConfig(t, "s1", "eu"), authz.authorize)

	_, err := nats.Connect(s.ClientURL(), nats.Token("into-federation"), nats.MaxReconnects(0))
	must.Error(t, err)

	admin, err := nats.Connect(s.ClientURL(), nats.Token("admin"), nats.MaxReconnects(0))
	must.NoError(t, err)
	admin.Close()
	fed, err := s.ConnectFederation()
	must.NoError(t, err)
	fed.Close()
}
