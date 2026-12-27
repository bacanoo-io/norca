// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package pool

import (
	"net"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/tlsutil"
)

// DialTimeout is how long the RPC port of a server has to take a connection,
// and then again to answer the TLS handshake and the first bytes on it.
const DialTimeout = 10 * time.Second

// Dial connects to the RPC port of a server and sets the mode of the
// connection. Without TLS tlsWrap is nil. greet, unless it is nil, sends and
// reads what comes next in that mode before the connection is used.
//
// timeout limits the TCP connection, and once more everything after it: the
// kernel of a machine takes connections for a server that stands still, so
// without the second limit the caller waits until that server goes on. The
// connection that is returned has no deadline.
func Dial(addr string, timeout time.Duration, tlsWrap tlsutil.Wrapper, mode RPCType, greet func(net.Conn) error) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}

	ready, err := setMode(conn, timeout, tlsWrap, mode, greet)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return ready, nil
}

// setMode does what Dial does on the TCP connection.
func setMode(tcp net.Conn, timeout time.Duration, tlsWrap tlsutil.Wrapper, mode RPCType, greet func(net.Conn) error) (net.Conn, error) {
	if err := tcp.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}

	conn := tcp
	if tlsWrap != nil {
		// Switch the connection into TLS mode
		if _, err := tcp.Write([]byte{byte(RpcTLS)}); err != nil {
			return nil, err
		}

		// The handshake runs here or with the first write, as the wrapper
		// has it.
		var err error
		if conn, err = tlsWrap(tcp); err != nil {
			return nil, err
		}
	}

	if _, err := conn.Write([]byte{byte(mode)}); err != nil {
		return nil, err
	}
	if greet != nil {
		if err := greet(conn); err != nil {
			return nil, err
		}
	}

	if err := tcp.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return conn, nil
}
