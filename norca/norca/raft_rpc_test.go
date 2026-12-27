// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
)

// The time limit of a dial of Raft holds for the TLS handshake, too: a peer
// that takes the connection and stands still gives an error.
func TestRaftLayer_Dial_SilentPeer(t *testing.T) {
	ci.Parallel(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0") // the kernel takes the connection
	must.NoError(t, err)
	defer func() { _ = ln.Close() }()

	layer := NewRaftLayer(ln.Addr(), func(conn net.Conn) (net.Conn, error) {
		return tls.Client(conn, &tls.Config{ServerName: "server.global.norca"}), nil
	})
	defer func() { _ = layer.Close() }()

	errCh := make(chan error, 1)
	go func() {
		_, err := layer.Dial(raft.ServerAddress(ln.Addr().String()), 200*time.Millisecond)
		errCh <- err
	}()
	select {
	case err := <-errCh:
		must.ErrorContains(t, err, "timeout")
	case <-time.After(10 * time.Second):
		t.Fatal("the dial still waits for the peer")
	}
}
