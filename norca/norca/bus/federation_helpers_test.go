// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// federationTestConfig is testConfig for a server of the region with the
// federation on: the domain of the region, 16 MiB for the account FEDERATION
// and a leaf listener on a free port (the default port is never used in a
// test). A test that checks the limit itself overrides FederationMaxBytes.
//
// The client, cluster and leaf ports come from one Grab: the allocator holds
// the ports of one Grab open until it has them all, so they differ, while a
// second Grab may get a port the first one has just let go.
func federationTestConfig(t *testing.T, name, region string) *Config {
	t.Helper()
	c := testConfig(t, name)
	c.Region = region
	c.JetStreamDomain = FederationDomain(region)
	c.Federation = true
	c.FederationMaxBytes = 16 << 20
	ports := ci.PortAllocator.Grab(3)
	c.Port, c.ClusterPort, c.LeafNodes.Port = ports[0], ports[1], ports[2]
	return c
}

// testCA is a certificate authority of a test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	must.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

// issue makes a certificate of the CA for the name and 127.0.0.1, usable as
// a server and as a client certificate.
func (ca *testCA) issue(t *testing.T, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	must.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// serverTLS is the TLS configuration of a listener that takes the clients
// of the CA only.
func (ca *testCA) serverTLS(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    ca.pool,
		MinVersion:   tls.VersionTLS12,
	}
}

// leafHandshake dials the leaf listener at addr as a leaf node does: it reads
// the INFO in the clear, then starts TLS with conf and sends its CONNECT. It
// returns the error of the handshake or, with TLS 1.3, of the first read after
// it, where a refused client certificate shows. Anything the server sends
// back counts as accepted: the test authorizer grants no leaf, so the server
// answers with an authorization error.
func leafHandshake(t *testing.T, addr string, conf *tls.Config) error {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	must.NoError(t, err)
	defer conn.Close()
	must.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = bufio.NewReader(conn).ReadString('\n')
	must.NoError(t, err, must.Sprint("the leaf listener sent no INFO"))

	tc := tls.Client(conn, conf)
	if err := tc.Handshake(); err != nil {
		return err
	}
	if _, err := tc.Write([]byte("CONNECT {\"verbose\":false}\r\nPING\r\n")); err != nil {
		return err
	}
	buf := make([]byte, 256)
	n, err := tc.Read(buf)
	if n > 0 {
		return nil
	}
	return err
}

// rawLeaf is a leaf connection to a hub that speaks the protocol by hand, as
// a region does that holds the credentials of a link but ignores its own
// server's checks: only the checks of the hub apply to it.
type rawLeaf struct {
	t        *testing.T
	conn     net.Conn
	mu       sync.Mutex
	got      []string
	payloads []string
	closed   bool
}

// dialRawLeaf connects to the leaf listener on port as the leaf of the user,
// which the hub reads as the token of the region, and waits for the hub's
// verdict on the connection.
func dialRawLeaf(t *testing.T, port int, user string) *rawLeaf {
	t.Helper()
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	must.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	l := &rawLeaf{t: t, conn: c}
	go l.read()
	time.Sleep(200 * time.Millisecond)
	l.send(fmt.Sprintf(`CONNECT {"user":%q,"name":"raw-%s","headers":true}`+"\r\n", user, user))
	l.send("PING\r\n")
	time.Sleep(500 * time.Millisecond)
	return l
}

// read answers the pings of the hub and keeps its messages and errors, until
// the connection closes.
func (l *rawLeaf) read() {
	r := bufio.NewReaderSize(l.conn, 64*1024)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			l.mu.Lock()
			l.closed = true
			l.mu.Unlock()
			return
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "PING"):
			_, _ = l.conn.Write([]byte("PONG\r\n"))
		case strings.HasPrefix(line, "-ERR"):
			l.mu.Lock()
			l.got = append(l.got, line)
			l.payloads = append(l.payloads, "")
			l.mu.Unlock()
		case strings.HasPrefix(line, "LMSG") || strings.HasPrefix(line, "HMSG"):
			// The last field is the size of the headers and the data, which
			// follow the line, then CRLF.
			f := strings.Fields(line)
			size, err := strconv.Atoi(f[len(f)-1])
			if err != nil || size < 0 {
				continue
			}
			payload := make([]byte, size+2)
			if _, err := io.ReadFull(r, payload); err != nil {
				l.mu.Lock()
				l.closed = true
				l.mu.Unlock()
				return
			}
			l.mu.Lock()
			l.got = append(l.got, line)
			l.payloads = append(l.payloads, string(payload[:size]))
			l.mu.Unlock()
		}
	}
}

// payloadsOf returns the data (with the headers) of the messages the hub sent
// on the subject.
func (l *rawLeaf) payloadsOf(subject string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for i, line := range l.got {
		if f := strings.Fields(line); len(f) >= 2 && f[1] == subject {
			out = append(out, l.payloads[i])
		}
	}
	return out
}

// send writes to the hub. A write on a link the hub closed fails, and the
// test sees the closed link in isClosed.
func (l *rawLeaf) send(s string) {
	_, _ = l.conn.Write([]byte(s))
}

// isClosed reports whether the hub closed the link.
func (l *rawLeaf) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// lmsg sends a message with an optional reply subject and a header block.
func (l *rawLeaf) lmsg(subject, reply, hdr, data string) {
	h := "NATS/1.0\r\n" + hdr + "\r\n"
	r := ""
	if reply != "" {
		r = reply + " "
	}
	l.send(fmt.Sprintf("HMSG %s %s%d %d\r\n%s%s\r\n", subject, r, len(h), len(h)+len(data), h, data))
}

// subscribe sends the interest of the leaf in the subjects.
func (l *rawLeaf) subscribe(subjects ...string) {
	for _, subject := range subjects {
		l.send(fmt.Sprintf("LS+ %s\r\n", subject))
	}
}

// received returns the message and error lines the hub sent.
func (l *rawLeaf) received() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.got)
}

// subjects returns the subjects of the messages the hub sent.
func (l *rawLeaf) subjects() []string {
	var out []string
	for _, line := range l.received() {
		if f := strings.Fields(line); len(f) >= 2 && !strings.HasPrefix(line, "-ERR") {
			out = append(out, f[1])
		}
	}
	return out
}
