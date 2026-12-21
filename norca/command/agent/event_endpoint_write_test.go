// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/docker/docker/pkg/ioutils"
	"github.com/shoenig/test/must"
)

// TestWriteStreamedEvent_IdleStream asserts that a stream which has nothing
// to send for longer than the write timeout, or only a heartbeat, keeps
// delivering events and ends cleanly. The write timeout bounds a write in
// progress only: on HTTP/2 a deadline that passes resets the stream even
// with no write in progress, and on HTTP/1.1 it fails the end of the
// response.
func TestWriteStreamedEvent_IdleStream(t *testing.T) {
	ci.Parallel(t)

	const timeout = 300 * time.Millisecond
	const idle = 3 * timeout

	// an event, the heartbeat of the event stream, another event; the
	// stream has nothing to send for idle after each, before it ends
	writes := []string{`{"Index":1}`, `{}`, `{"Index":2}`}
	want := `{"Index":1}` + "\n" + `{}` + "\n" + `{"Index":2}` + "\n"

	cases := []struct {
		name  string
		http2 bool
	}{
		{name: "HTTP/1.1", http2: false},
		{name: "HTTP/2.0", http2: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)

			handlerErr := make(chan error, 1)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rc := http.NewResponseController(w)
				output := ioutils.NewWriteFlusher(w)
				for _, data := range writes {
					if err := writeStreamedEvent(rc, output, []byte(data), timeout); err != nil {
						handlerErr <- err
						return
					}
					time.Sleep(idle)
				}
				handlerErr <- nil
			}))
			if tc.http2 {
				srv.EnableHTTP2 = true
				srv.StartTLS()
			} else {
				srv.Start()
			}
			defer srv.Close()

			resp, err := srv.Client().Get(srv.URL)
			must.NoError(t, err)
			defer resp.Body.Close()
			must.Eq(t, tc.name, resp.Proto)

			body, err := io.ReadAll(resp.Body)
			must.NoError(t, err, must.Sprint("the stream broke after an idle period"))
			must.Eq(t, want, string(body))
			must.NoError(t, <-handlerErr)
		})
	}
}

// stuckClientHandler writes event to the client until a write fails, and
// sends the error to done.
func stuckClientHandler(event []byte, timeout time.Duration, done chan<- error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		w.WriteHeader(http.StatusOK)
		for {
			if err := writeStreamedEvent(rc, w, event, timeout); err != nil {
				done <- err
				return
			}
		}
	})
}

// TestWriteStreamedEvent_StuckClient asserts that writing events to a client
// that keeps its connection but stops reading fails once the write timeout
// passes, rather than blocking the handler for good.
func TestWriteStreamedEvent_StuckClient(t *testing.T) {
	ci.Parallel(t)

	event := make([]byte, 64*1024)
	for i := range event {
		event[i] = 'x'
	}

	done := make(chan error, 1)
	srv := httptest.NewServer(stuckClientHandler(event, 200*time.Millisecond, done))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	must.NoError(t, err)
	defer conn.Close()
	if tcp, ok := conn.(*net.TCPConn); ok {
		must.NoError(t, tcp.SetReadBuffer(4096))
	}
	_, err = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", srv.Listener.Addr())
	must.NoError(t, err)
	// read the status line only, then stop reading
	_, err = bufio.NewReader(conn).ReadString('\n')
	must.NoError(t, err)

	select {
	case err := <-done:
		must.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the handler is still blocked on a client that does not read")
	}
}

// TestWriteStreamedEvent_StuckClientHTTP2 is TestWriteStreamedEvent_StuckClient
// over HTTP/2: the client never reads the body, so the server runs out of
// flow control window and its write blocks until the write timeout resets
// the stream.
func TestWriteStreamedEvent_StuckClientHTTP2(t *testing.T) {
	ci.Parallel(t)

	event := make([]byte, 64*1024)
	for i := range event {
		event[i] = 'x'
	}

	done := make(chan error, 1)
	srv := httptest.NewUnstartedServer(stuckClientHandler(event, 200*time.Millisecond, done))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	// the response headers only; the body is never read
	resp, err := srv.Client().Get(srv.URL)
	must.NoError(t, err)
	defer resp.Body.Close()
	must.Eq(t, "HTTP/2.0", resp.Proto)

	select {
	case err := <-done:
		must.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the handler is still blocked on a client that does not read")
	}
}
