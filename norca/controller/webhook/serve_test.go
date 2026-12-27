// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package webhook

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"
)

// pipeListener gives the server the connections that a test makes in memory, so
// that a time limit takes no time.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error   { close(l.closed); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// A client that never ends its request does not keep its connection.
func TestServe_UnfinishedRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		sent string
		want time.Duration
	}{
		"in the headers": {"POST / HTTP/1.1\r\nHost: x\r\n", headerTimeout},
		"in the body":    {"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{", requestTimeout},
		"after one":      {"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n", requestTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ln := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
				ctx, cancel := context.WithCancel(t.Context())
				served := make(chan error, 1)
				go func() {
					served <- Serve(ctx, ln, Validating(func(context.Context, *Request) ([]string, error) { return nil, nil }))
				}()

				client, server := net.Pipe()
				defer client.Close()
				ln.conns <- server
				start := time.Now()
				closed := make(chan time.Duration, 1)
				go func() {
					_, _ = io.Copy(io.Discard, client)
					closed <- time.Since(start)
				}()
				_, err := io.WriteString(client, tc.sent)
				must.NoError(t, err)

				select {
				case took := <-closed:
					// The server waits a little between its answer and the end.
					must.Between(t, tc.want, took, tc.want+time.Second)
				case <-time.After(time.Hour):
					t.Error("the connection is still open after an hour")
				}
				_ = client.Close()
				cancel()
				must.NoError(t, <-served)
			})
		})
	}
}

// A request that is slow, but within the limit, is answered.
func TestServe_SlowRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		served := make(chan error, 1)
		go func() {
			served <- Serve(ctx, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := io.Copy(io.Discard, r.Body)
				if err == nil && r.Context().Err() == nil {
					_, _ = io.WriteString(w, "read")
				}
			}))
		}()
		client, server := net.Pipe()
		defer client.Close()
		ln.conns <- server
		_, err := io.WriteString(client, "POST / HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: 2\r\n\r\n{")
		must.NoError(t, err)
		time.Sleep(requestTimeout - time.Second)
		_, err = io.WriteString(client, "}")
		must.NoError(t, err)
		answer, err := io.ReadAll(client)
		must.NoError(t, err)
		must.StrContains(t, string(answer), "read")
		cancel()
		must.NoError(t, <-served)
	})
}
