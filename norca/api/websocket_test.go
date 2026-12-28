// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/gorilla/websocket"
	"github.com/shoenig/test/must"
)

func execOf(ctx context.Context, c *Client) error {
	_, err := c.Allocations().Exec(ctx, &Allocation{ID: "a", NodeID: "n"}, "web", false,
		[]string{"sh"}, strings.NewReader(""), io.Discard, io.Discard, nil, nil)
	return err
}

// The error of a refused exec has the answer of the server as a text, compressed
// or not.
func TestAllocations_Exec_Refused(t *testing.T) {
	testutil.Parallel(t)

	for _, compressed := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !compressed {
				http.Error(w, PermissionDeniedErrorContent, http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusForbidden)
			zw := gzip.NewWriter(w)
			_, _ = zw.Write([]byte(PermissionDeniedErrorContent))
			_ = zw.Close()
		}))
		t.Cleanup(srv.Close)

		c, err := NewClient(&Config{Address: srv.URL})
		must.NoError(t, err)
		err = execOf(context.Background(), c)
		must.EqError(t, err, "Unexpected response code: 403 (Permission denied)")
	}
}

// Exec ends with its context while it waits for any of the answers that it needs
// to get a connection.
func TestAllocations_Exec_CancelBeforeConnected(t *testing.T) {
	testutil.Parallel(t)

	for _, silent := range []string{"/v1/node/n", "/v1/agent/self", "/v1/client/allocation/a/exec"} {
		t.Run(silent, func(t *testing.T) {
			testutil.Parallel(t)

			reached := make(chan struct{}, 10)
			end := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case silent:
					reached <- struct{}{}
					<-end
				case "/v1/node/n":
					_, _ = w.Write([]byte(`{"ID":"n","Status":"ready","HTTPAddr":"` + r.Host + `"}`))
				default:
					http.Error(w, "no", http.StatusInternalServerError)
				}
			}))
			t.Cleanup(srv.Close)
			defer close(end)

			c, err := NewClient(&Config{Address: srv.URL})
			must.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- execOf(ctx, c) }()

			<-reached
			cancel()
			select {
			case err := <-done:
				must.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("Exec goes on after its context ended")
			}
		})
	}
}

// The context ends the wait for the connection, not the connection.
func TestClient_websocket_ContextAfterConnected(t *testing.T) {
	testutil.Parallel(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteMessage(websocket.TextMessage, []byte("answer"))
	}))
	t.Cleanup(srv.Close)

	c, err := NewClient(&Config{Address: srv.URL})
	must.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	conn, _, err := c.websocket("/v1/x", (&QueryOptions{}).WithContext(ctx))
	must.NoError(t, err)
	defer conn.Close()
	cancel()
	must.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("x")))
	_, data, err := conn.ReadMessage()
	must.NoError(t, err)
	must.Eq(t, "answer", string(data))
}

// Without a timeout of the HTTP client, the wait for an answer to the handshake
// ends too: a node that accepts connections and does nothing more is given up for
// the way through the servers.
func TestClient_websocket_HandshakeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := NewClient(&Config{Address: "http://node", HttpClient: &http.Client{Transport: &http.Transport{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				client, server := net.Pipe()
				go func() { _, _ = io.Copy(io.Discard, server) }()
				return client, nil
			},
		}}})
		must.NoError(t, err)

		start := time.Now()
		_, _, err = c.websocket("/v1/client/allocation/a/exec", nil)
		var netErr net.Error
		must.True(t, errors.As(err, &netErr) && netErr.Timeout(), must.Sprint(err))
		must.Eq(t, 45*time.Second, time.Since(start))
	})
}

// execServer runs the exec of an allocation: it sends a line to each of the
// outputs, waits for the end of the input and ends with the code 7.
func execServer(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/client/allocation/a/exec" {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		line := &ExecStreamingIOOperation{Data: []byte("line\n")}
		_ = conn.WriteJSON(ExecStreamingOutput{Stdout: line})
		_ = conn.WriteJSON(ExecStreamingOutput{Stderr: line})
		for {
			var in ExecStreamingInput
			if err := conn.ReadJSON(&in); err != nil {
				return
			}
			if in.Stdin != nil && in.Stdin.Close {
				_ = conn.WriteJSON(ExecStreamingOutput{Exited: true, Result: &ExecStreamingExitResult{ExitCode: 7}})
			}
		}
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(&Config{Address: srv.URL})
	must.NoError(t, err)
	return c
}

// A stream that is nil has no input, or takes the output and drops it.
func TestAllocations_Exec_NilStreams(t *testing.T) {
	testutil.Parallel(t)

	code, err := execServer(t).Allocations().Exec(context.Background(), &Allocation{ID: "a", NodeID: "n"}, "web", false,
		[]string{"sh"}, nil, nil, nil, nil, nil)
	must.NoError(t, err)
	must.Eq(t, 7, code)
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// Output that cannot be written is not lost without a word.
func TestAllocations_Exec_OutputError(t *testing.T) {
	testutil.Parallel(t)

	full := failingWriter{err: errors.New("disk full")}
	for name, out := range map[string][2]io.Writer{
		"stdout": {full, io.Discard},
		"stderr": {io.Discard, full},
	} {
		_, err := execServer(t).Allocations().Exec(context.Background(), &Allocation{ID: "a", NodeID: "n"}, "web", false,
			[]string{"sh"}, strings.NewReader(""), out[0], out[1], nil, nil)
		must.ErrorIs(t, err, full.err)
		must.ErrorContains(t, err, "failed to write "+name)
	}
}
