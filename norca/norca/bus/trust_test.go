// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"testing"

	"github.com/shoenig/test/must"
)

// TestRouteTrust_HandshakeDuringReload checks a route whose handshake began
// under the TLS configuration before a reload and ends after the check of the
// open routes: nothing would check it again, so the reloaded configuration
// decides on it as well.
func TestRouteTrust_HandshakeDuringReload(t *testing.T) {
	refused := errors.New("distrusted")
	state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Raw: []byte("peer")}}}
	server, client := net.Pipe()
	t.Cleanup(func() { _, _ = server.Close(), client.Close() })

	var trust routeTrust
	old := trust.wrap(&tls.Config{VerifyConnection: func(tls.ConnectionState) error { return nil }})
	accepting, err := old.GetConfigForClient(&tls.ClientHelloInfo{Conn: server})
	must.NoError(t, err)

	closed, redial := trust.recheck(func(tls.ConnectionState) error { return refused })
	must.SliceEmpty(t, closed)
	must.False(t, redial)

	must.ErrorIs(t, old.VerifyConnection(state), refused, must.Sprint("a dialled route"))
	must.ErrorIs(t, accepting.VerifyConnection(state), refused, must.Sprint("an accepted route"))
	must.MapEmpty(t, trust.dialled)
	must.MapEmpty(t, trust.accepted)

	// A later reload that trusts the peer again counts from then on.
	trust.recheck(func(tls.ConnectionState) error { return nil })
	must.NoError(t, old.VerifyConnection(state))
	must.NoError(t, accepting.VerifyConnection(state))
	must.MapLen(t, 1, trust.dialled)
	must.MapLen(t, 1, trust.accepted)
}
