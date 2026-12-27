// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// Whatever a connection sends as its token, the bus refuses it and goes on:
// as a client, as a reader of the change streams, and as a leaf node.
func TestBusServer_MalformedToken(t *testing.T) {
	ci.Parallel(t)
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		enableBus(t)(c)
		c.Bus.LeafNodes.Enabled = true
		c.Bus.LeafNodes.Port = ci.PortAllocator.Grab(1)[0]
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	for _, token := range []string{
		"no-token",
		"a.b.c",
		unsignedToken(`null`),
		unsignedToken(`{"alg":1,"kid":1}`),
		unsignedToken(`{"alg":"EdDSA","typ":"JWT","kid":1}`),
		unsignedToken(`{"alg":"EdDSA","typ":"JWT","kid":{"a":"b"}}`),
	} {
		_, err := nats.Connect(busURL(s), nats.Token(token))
		must.ErrorIs(t, err, nats.ErrAuthorization)
		_, err = nats.Connect(busURL(s), nats.UserInfo(bus.ReaderUser, token))
		must.ErrorIs(t, err, nats.ErrAuthorization)

		grant, err := s.busAuthorize(bus.Credentials{Token: token, Leaf: true})
		must.Error(t, err)
		must.Nil(t, grant)
	}

	nc, err := nats.Connect(busURL(s), nats.Token(root.SecretID))
	must.NoError(t, err)
	nc.Close()
}

// A defect in the authentication refuses the connection and is logged with
// its stack; it does not end the server.
func TestBusAuthorize_Panic(t *testing.T) {
	ci.Parallel(t)
	cases := map[string]bus.Credentials{
		"node":   {Username: "node", Password: "the-secret"},
		"client": {Token: "the-secret"},
		"reader": {Username: bus.ReaderUser, Password: "the-secret"},
		"leaf":   {Token: "the-secret", Leaf: true},
	}
	for name, creds := range cases {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			// A server without its state and configuration panics on any use
			// of them.
			s := &Server{logger: hclog.NewInterceptLogger(&hclog.LoggerOptions{Output: &log})}
			grant, err := s.busAuthorize(creds)
			must.Error(t, err)
			must.Nil(t, grant)
			must.StrContains(t, log.String(), "[ERROR]")
			must.StrContains(t, log.String(), "nil pointer dereference")
			must.StrContains(t, log.String(), "busGrant")
			must.StrNotContains(t, log.String(), "the-secret")
		})
	}
}
