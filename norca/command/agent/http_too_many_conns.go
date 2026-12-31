// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"crypto/tls"
	"io"
	"net"
	"time"
)

const (
	// tooManyConnsTimeout is the time a TLS client over
	// http_max_conns_per_client has for its handshake when
	// https_handshake_timeout is 0 (no timeout). It is the default of
	// https_handshake_timeout.
	tooManyConnsTimeout = 5 * time.Second

	// tooManyConnsRequestWait is how long the 429 waits for the request of
	// the client, and then again for the client to take it.
	tooManyConnsRequestWait = time.Second

	// tooManyConnsDrain is the most that is read of a refused request after
	// the 429.
	tooManyConnsDrain = 256 << 10

	// tooManyConnsWriters is the most connections that are being told 429
	// at a time. Each one holds a goroutine and a file descriptor for as
	// long as its client takes, the times above at most; the rate limit of
	// the answers alone would allow 100 of them and 10 more for every
	// second of that.
	tooManyConnsWriters = 100
)

// tooManyConns tells the clients over http_max_conns_per_client 429.
//
// The answer waits for the first bytes of the request, for a short time: an
// HTTP client takes an answer that comes before its request for a fault of
// the connection, and its user never learns of the 429. With TLS the
// handshake comes first, which takes the client's round trips. But the
// http.Server calls the hook that refuses a connection before it accepts
// the next one. So all this runs in a goroutine of its own, on the network
// connection that was taken away from the server (connprefix.Detach). At
// most cap(slots) of them run at a time.
type tooManyConns struct {
	config   *tls.Config // nil without TLS
	timeout  time.Duration
	response []byte
	slots    chan struct{}
}

// newTooManyConns gets a nil config for a server without TLS. A
// handshakeTimeout of 0 means tooManyConnsTimeout.
func newTooManyConns(config *tls.Config, handshakeTimeout time.Duration, response []byte, writers int) *tooManyConns {
	if handshakeTimeout <= 0 {
		handshakeTimeout = tooManyConnsTimeout
	}
	if config != nil {
		// The answer is an HTTP/1.1 response: do not agree on HTTP/2.
		config = config.Clone()
		config.NextProtos = []string{"http/1.1"}
	}

	return &tooManyConns{
		config:   config,
		timeout:  handshakeTimeout,
		response: response,
		slots:    make(chan struct{}, writers),
	}
}

// answer takes over conn, the network connection of a client, and closes
// it: after the answer, or when the client is too slow to take it, or
// at once and without an answer when too many answers are on their way. It
// does not wait for any of that, and reports whether an answer is on its
// way.
func (a *tooManyConns) answer(conn net.Conn) bool {
	select {
	case a.slots <- struct{}{}:
	default:
		conn.Close()
		return false
	}

	go func() {
		defer func() { <-a.slots }()

		a.tell(conn)
	}()
	return true
}

// tell gives the client of conn the answer and closes conn.
func (a *tooManyConns) tell(netConn net.Conn) {
	defer netConn.Close()
	conn := netConn
	if a.config != nil {
		tlsConn := tls.Server(netConn, a.config)
		netConn.SetDeadline(time.Now().Add(a.timeout))
		if tlsConn.Handshake() != nil {
			return
		}
		conn = tlsConn
	}

	// A client that sends nothing is told after the wait.
	conn.SetDeadline(time.Now().Add(tooManyConnsRequestWait))
	conn.Read(make([]byte, 1024))

	conn.SetDeadline(time.Now().Add(tooManyConnsRequestWait))
	if _, err := conn.Write(a.response); err != nil {
		return
	}
	// Closed with a part of the request unread, the connection would be
	// reset, and the client could lose the answer. The client closes it when
	// it has the answer.
	if c, ok := conn.(interface{ CloseWrite() error }); ok {
		c.CloseWrite()
	}
	io.CopyN(io.Discard, netConn, tooManyConnsDrain)
}
