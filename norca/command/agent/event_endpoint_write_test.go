// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		w.WriteHeader(http.StatusOK)
		for {
			if err := writeStreamedEvent(rc, w, event, 200*time.Millisecond); err != nil {
				done <- err
				return
			}
		}
	}))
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
