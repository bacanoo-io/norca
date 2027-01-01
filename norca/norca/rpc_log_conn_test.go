// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/rpc"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// shownConn is a connection with an address, which notes when somebody formats it. That
// reads all its fields, while another goroutine works with them.
type shownConn struct {
	net.Conn
	shown atomic.Bool
}

func (c *shownConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 4711}
}

func (c *shownConn) Format(f fmt.State, _ rune) {
	c.shown.Store(true)
	_, _ = io.WriteString(f, "the whole connection")
}

// An error of a connection is logged with the address of the other side only.
func TestRPC_ErrorsLogTheAddress(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()

	header := new(bytes.Buffer)
	must.NoError(t, codec.NewEncoder(header, structs.MsgpackHandle).Encode(structs.StreamingRpcHeader{Method: "Nothing.Known"}))
	for name, tc := range map[string]struct {
		sent   []byte
		handle func(*rpcHandler, net.Conn)
	}{
		"request": {[]byte("no request"), func(r *rpcHandler, c net.Conn) {
			r.handleNomadConn(t.Context(), c, rpc.NewServer())
		}},
		"header of a stream": {[]byte("no header"), func(r *rpcHandler, c net.Conn) { r.handleStreamingConn(c) }},
		"method of a stream": {header.Bytes(), func(r *rpcHandler, c net.Conn) { r.handleStreamingConn(c) }},
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			r := &rpcHandler{srv: s, logger: hclog.New(&hclog.LoggerOptions{Output: &logged})}
			here, there := net.Pipe()
			defer there.Close()
			conn := &shownConn{Conn: here}
			go func() {
				_, _ = there.Write(tc.sent)
				_, _ = io.Copy(io.Discard, there)
			}()
			tc.handle(r, conn)
			must.StrContains(t, logged.String(), "remote_addr=192.0.2.7:4711")
			must.False(t, conn.shown.Load())
		})
	}
}
