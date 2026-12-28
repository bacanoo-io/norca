// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"crypto/tls"
	"errors"
	"maps"
	"net"
	"slices"
	"sync"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/helper/connprefix"
	"github.com/bacanoo-io/norca/norca/helper/tlsutil"
)

// openConns are the open connections of an HTTP listener. An http.Server knows its own
// only, and not those that a handler has hijacked (exec websockets).
type openConns struct {
	lock   sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool // by closeAll
}

// listener returns ln, whose connections run on those of a connprefix.TrackListener, so
// that they are among the open ones from the moment they are accepted.
func (o *openConns) listener(ln net.Listener) net.Listener {
	return openConnsListener{Listener: ln, open: o}
}

type openConnsListener struct {
	net.Listener
	open *openConns
}

func (l openConnsListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.open.add(conn)
	return conn, nil
}

func (o *openConns) add(conn net.Conn) {
	o.lock.Lock()
	if o.closed {
		o.lock.Unlock()
		closeSocket(conn)
		return
	}
	if o.conns == nil {
		o.conns = make(map[net.Conn]struct{})
	}
	o.conns[conn] = struct{}{}
	o.lock.Unlock()

	connprefix.AfterClose(conn, func() {
		o.lock.Lock()
		defer o.lock.Unlock()
		delete(o.conns, conn)
	})
}

// closeAll closes the connections at once, and those that come later.
func (o *openConns) closeAll() {
	o.lock.Lock()
	o.closed = true
	conns := slices.Collect(maps.Keys(o.conns))
	o.lock.Unlock()

	// Without the lock, which a connection takes when it is closed.
	for _, conn := range conns {
		closeSocket(conn)
	}
}

// closeSocket closes conn without the last message of TLS, for which the close
// could wait.
func closeSocket(conn net.Conn) {
	if c, ok := conn.(*tls.Conn); ok {
		conn = c.NetConn()
	}
	_ = conn.Close()
}

// recheck closes the connections that conf, the new TLS configuration of the listener,
// would refuse, when it asks for client certificates. It does not wait for the end.
func (o *openConns) recheck(conf *tls.Config, logger log.Logger) {
	if conf == nil || conf.ClientAuth != tls.RequireAndVerifyClientCert {
		return
	}
	o.lock.Lock()
	defer o.lock.Unlock()
	for conn := range o.conns {
		// The certificate is known after the handshake, for which the client may take its
		// time, and the close may wait for the client too.
		go func() {
			if err := verifyConnAgain(conf, conn); err != nil {
				logger.Info("closing an HTTP connection that the reloaded TLS configuration refuses",
					"remote", conn.RemoteAddr().String(), "error", err)
				_ = conn.Close()
			}
		}()
	}
}

func verifyConnAgain(conf *tls.Config, conn net.Conn) error {
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return errors.New("the connection is without TLS")
	}
	if err := tlsConn.Handshake(); err != nil { // waits for the one that goes on
		return err
	}
	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return errors.New("the client has no certificate")
	}
	return tlsutil.VerifyClientAgain(conf, &state)
}
