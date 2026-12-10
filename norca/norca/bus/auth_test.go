// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/hashicorp/go-hclog"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/shoenig/test/must"
)

// The kind of a grant, the kind of the connection and the account fit
// together: a leaf node holds a leaf grant in a reader account or a
// federation link in FEDLINK, nothing else gets into FEDLINK, and no other
// connection gets into FEDERATION but the server's own federation
// connection.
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
		{name: "federation link", leaf: true, grant: Grant{Kind: KindFederation, Name: "us", Account: FederationLinkAccountName}, ok: true},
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
		{name: "client with a federation grant", grant: Grant{Kind: KindFederation, Name: "us", Account: FederationLinkAccountName}},
		{name: "client with a leaf grant", grant: Grant{Kind: KindLeaf, Name: "r", Account: reader}},
		{name: "leaf with a token grant", leaf: true, grant: Grant{Kind: KindToken, Name: "t"}},
		{name: "internal grant from the authorizer", grant: Grant{Kind: KindInternal, Name: "server", All: true}},
		{name: "leaf with an internal grant", leaf: true, internal: true, grant: Grant{Kind: KindInternal, Name: "server"}},

		// Refused: the account.
		{name: "federation link in FEDERATION", leaf: true, grant: Grant{Kind: KindFederation, Name: "us", Account: FederationAccountName}},
		{name: "token in FEDLINK", grant: Grant{Kind: KindToken, Name: "t", All: true, Account: FederationLinkAccountName}},
		{name: "node in FEDLINK", grant: Grant{Kind: KindNode, Name: "n1", Account: FederationLinkAccountName}},
		{name: "leaf reader in FEDLINK", leaf: true, grant: Grant{Kind: KindLeaf, Name: "r", Account: FederationLinkAccountName}},
		{
			name:     "server grant in FEDLINK",
			internal: true,
			grant:    Grant{Kind: KindInternal, Name: "server", All: true, Account: FederationLinkAccountName},
		},
		{
			name:     "server federation grant in FEDLINK",
			internal: true,
			grant:    Grant{Kind: KindInternal, Name: "server-federation", All: true, Account: FederationLinkAccountName},
		},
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

// fakeClientAuth is a connection being authenticated, for Check.
type fakeClientAuth struct {
	opts   natsserver.ClientOpts
	kind   int
	remote net.Addr
}

func (f *fakeClientAuth) GetOpts() *natsserver.ClientOpts             { return &f.opts }
func (f *fakeClientAuth) GetTLSConnectionState() *tls.ConnectionState { return nil }
func (f *fakeClientAuth) RegisterUser(*natsserver.User)               {}
func (f *fakeClientAuth) RemoteAddress() net.Addr                     { return f.remote }
func (f *fakeClientAuth) GetNonce() []byte                            { return nil }
func (f *fakeClientAuth) Kind() int                                   { return f.kind }
func (f *fakeClientAuth) GetID() uint64                               { return 1 }

// A refused federation link is logged at warning level with its reason, at
// most once a minute per remote host whatever its port; any other refusal at
// debug level.
func TestAuth_FederationRefusalLogged(t *testing.T) {
	t.Parallel()

	logs := &logBuffer{}
	s := &Server{
		logger: hclog.New(&hclog.LoggerOptions{Level: hclog.Debug, Output: logs}),
		authz: func(c Credentials) (*Grant, error) {
			if c.Token != "" {
				return nil, errors.New("unknown token")
			}
			return nil, fmt.Errorf("%w: the certificate names no region of the federation", ErrFederationLinkRefused)
		},
	}
	a := &clientAuth{s: s}
	port := 40000
	leaf := func(addr string, token string) *fakeClientAuth {
		port++ // every dial comes from another port
		return &fakeClientAuth{
			opts:   natsserver.ClientOpts{Token: token},
			kind:   natsserver.LEAF,
			remote: &net.TCPAddr{IP: net.ParseIP(addr), Port: port},
		}
	}
	warnings := func() int {
		return strings.Count(logs.String(), "[WARN]  bus federation link refused")
	}

	must.False(t, a.Check(leaf("10.0.0.1", "")))
	must.False(t, a.Check(leaf("10.0.0.1", "")))
	must.Eq(t, 1, warnings())
	must.StrContains(t, logs.String(), "names no region of the federation")
	must.Eq(t, 1, strings.Count(logs.String(), "[DEBUG] bus federation link refused"))
	must.False(t, a.Check(leaf("10.0.0.2", "")))
	must.Eq(t, 2, warnings())

	// Another refusal stays at debug level.
	must.False(t, a.Check(leaf("10.0.0.3", "token")))
	must.Eq(t, 2, warnings())
	must.StrContains(t, logs.String(), "[DEBUG] connection refused")

	// A minute later the host is logged at warning level again.
	now := time.Now()
	must.True(t, s.federationRefusalWarn(&net.TCPAddr{IP: net.ParseIP("10.0.0.4"), Port: 1}, now))
	must.False(t, s.federationRefusalWarn(&net.TCPAddr{IP: net.ParseIP("10.0.0.4"), Port: 2}, now.Add(59*time.Second)))
	must.True(t, s.federationRefusalWarn(&net.TCPAddr{IP: net.ParseIP("10.0.0.4"), Port: 3}, now.Add(61*time.Second)))
}

// The hosts of refused federation links are recorded up to
// federationRefusalHosts: inside one interval, the refusal of a new host past
// that is logged at debug level and not recorded. Once the interval has
// passed, one call sweeps the hosts and a new host warns again.
func TestAuth_FederationRefusalLogCapped(t *testing.T) {
	t.Parallel()

	logs := &logBuffer{}
	s := &Server{logger: hclog.New(&hclog.LoggerOptions{Level: hclog.Debug, Output: logs})}
	refused := fmt.Errorf("%w: the certificate names no region of the federation", ErrFederationLinkRefused)
	host := func(i int) net.Addr {
		return &net.TCPAddr{IP: net.IPv4(10, 1, byte(i/256), byte(i%256)), Port: 40000 + i}
	}
	recorded := func() int {
		s.refusalLock.Lock()
		defer s.refusalLock.Unlock()
		return len(s.refusalWarned)
	}

	for i := range 1100 {
		s.logRefusal(Credentials{Leaf: true, Remote: host(i)}, refused)
	}
	must.Eq(t, 1024, strings.Count(logs.String(), "[WARN]  bus federation link refused"))
	must.Eq(t, 76, strings.Count(logs.String(), "[DEBUG] bus federation link refused"))
	must.Eq(t, federationRefusalHosts, recorded())

	// A recorded host inside its interval stays at debug level.
	must.False(t, s.federationRefusalWarn(host(0), time.Now()))

	// After the interval, one call sweeps every host and records the new one.
	must.True(t, s.federationRefusalWarn(host(2000), time.Now().Add(federationRefusalInterval+time.Second)))
	must.Eq(t, 1, recorded())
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
