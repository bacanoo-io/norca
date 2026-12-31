// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

const (
	tooManyConnsTestCA   = "../../helper/tlsutil/testdata/norca-agent-ca.pem"
	tooManyConnsTestCert = "../../helper/tlsutil/testdata/regionFoo-server-norca.pem"
	tooManyConnsTestKey  = "../../helper/tlsutil/testdata/regionFoo-server-norca-key.pem"
)

// A TLS client over http_max_conns_per_client gets the 429 however long its
// handshake takes within https_handshake_timeout: the server gave itself
// 10ms for the handshake and the answer together, so a client that was not
// that fast (a round trip of more than a few milliseconds, or a busy
// server) only saw the connection closed (review finding MUK-34). A client
// that never finishes the handshake is closed at the handshake timeout.
func TestHTTP_ConnLimit_TLSAnswer(t *testing.T) {
	ci.Parallel(t)

	const handshakeTimeout = 3 * time.Second
	s := makeHTTPServer(t, func(c *Config) {
		c.Region = "regionFoo"
		c.TLSConfig = &config.TLSConfig{
			EnableHTTP: true,
			CAFile:     tooManyConnsTestCA,
			CertFile:   tooManyConnsTestCert,
			KeyFile:    tooManyConnsTestKey,
		}
		c.Limits.HTTPSHandshakeTimeout = handshakeTimeout.String()
		c.Limits.HTTPMaxConnsPerClient = pointer.Of(1)
		c.LogLevel = "ERROR"
	})
	defer s.Shutdown()
	addr := s.Server.Addr
	clientTLS := &tls.Config{InsecureSkipVerify: true}

	// the one connection the limit allows
	first, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, clientTLS)
	must.NoError(t, err)
	defer first.Close()

	// A client over the limit that starts its handshake late.
	slow, err := net.DialTimeout("tcp", addr, 5*time.Second)
	must.NoError(t, err)
	defer slow.Close()
	// A client over the limit that never starts it.
	stalled, err := net.DialTimeout("tcp", addr, 5*time.Second)
	must.NoError(t, err)
	defer stalled.Close()
	stalledAt := time.Now()

	time.Sleep(200 * time.Millisecond)
	must.NoError(t, slow.SetDeadline(time.Now().Add(10*time.Second)))
	slowTLS := tls.Client(slow, clientTLS)
	must.NoError(t, slowTLS.Handshake(), must.Sprint("the handshake of a client over the limit"))

	// The answer is the 429 and nothing else: the connection is closed.
	resp, err := http.ReadResponse(bufio.NewReader(slowTLS), nil)
	must.NoError(t, err)
	must.Eq(t, http.StatusTooManyRequests, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	must.NoError(t, err)
	must.StrContains(t, string(body), "too many concurrent connections")
	rest, err := io.ReadAll(slowTLS)
	must.NoError(t, err)
	must.Eq(t, "", string(rest))

	// The stalled client is closed when the handshake timeout is over, not
	// before and not much later.
	must.NoError(t, stalled.SetReadDeadline(time.Now().Add(handshakeTimeout+10*time.Second)))
	n, err := stalled.Read(make([]byte, 1))
	must.Eq(t, 0, n)
	must.ErrorIs(t, err, io.EOF)
	must.GreaterEq(t, handshakeTimeout-500*time.Millisecond, time.Since(stalledAt))

	// The limit still counts as before: the first connection holds the
	// slot, and once it is closed another connection is served.
	must.NoError(t, first.Close())
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, clientTLS)
			if err != nil {
				return err
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			if _, err := conn.Write([]byte("GET /v1/agent/health HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n")); err != nil {
				return err
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("status %s", resp.Status)
			}
			return nil
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(200*time.Millisecond),
	))
}

const tooManyConnsTestResponse = "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"

func newTestTooManyConns(t *testing.T, timeout time.Duration, writers int) *tooManyConns {
	cert, err := tls.LoadX509KeyPair(tooManyConnsTestCert, tooManyConnsTestKey)
	must.NoError(t, err)
	return newTooManyConns(&tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
	}, timeout, []byte(tooManyConnsTestResponse), writers)
}

// slotsFree waits until no answer of a is on its way.
func slotsFree(t *testing.T, a *tooManyConns) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return len(a.slots) == 0 }),
		wait.Timeout(10*time.Second),
		wait.Gap(10*time.Millisecond),
	))
}

// A client over http_max_conns_per_client gets the 429 as the answer to its
// request, and not before it: an HTTP client takes what comes earlier for a
// fault of the connection, and never tells its user of the 429. Then it gets
// the end of the connection, and no reset that could take the answer away.
func TestHTTP_ConnLimit_Answer(t *testing.T) {
	ci.Parallel(t)

	s := makeHTTPServer(t, func(c *Config) {
		c.Limits.HTTPMaxConnsPerClient = pointer.Of(1)
		c.LogLevel = "ERROR"
	})
	defer s.Shutdown()

	first, err := net.DialTimeout("tcp", s.Server.Addr, 5*time.Second)
	must.NoError(t, err)
	defer first.Close()

	client, err := net.DialTimeout("tcp", s.Server.Addr, 5*time.Second)
	must.NoError(t, err)
	defer client.Close()
	dialed := time.Now()
	must.NoError(t, client.SetReadDeadline(dialed.Add(200*time.Millisecond)))
	n, err := client.Read(make([]byte, 1))
	if time.Since(dialed) > tooManyConnsRequestWait/2 {
		t.Skip("this machine is too slow now to tell what came before the request")
	}
	must.Eq(t, 0, n, must.Sprint("an answer before the request"))
	must.ErrorIs(t, err, os.ErrDeadlineExceeded)

	must.NoError(t, client.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = client.Write([]byte("GET /v1/agent/health HTTP/1.1\r\nHost: test\r\n\r\n"))
	must.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	must.NoError(t, err)
	must.Eq(t, http.StatusTooManyRequests, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	must.NoError(t, err)
	must.StrContains(t, string(body), "too many concurrent connections")
	rest, err := io.ReadAll(client)
	must.NoError(t, err)
	must.Eq(t, "", string(rest))
}

// The answer comes after the handshake, as HTTP/1.1 also for a client that
// offers HTTP/2, and then the connection is closed.
func TestTooManyConns_Answer(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, tooManyConnsTimeout, newTestTooManyConns(t, 0, 1).timeout)

	a := newTestTooManyConns(t, 10*time.Second, 1)
	server, client := net.Pipe()
	defer client.Close()
	must.True(t, a.answer(server))

	must.NoError(t, client.SetDeadline(time.Now().Add(10*time.Second)))
	tlsClient := tls.Client(client, &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"h2", "http/1.1"},
	})
	must.NoError(t, tlsClient.Handshake())
	must.Eq(t, "http/1.1", tlsClient.ConnectionState().NegotiatedProtocol)

	resp, err := http.ReadResponse(bufio.NewReader(tlsClient), nil)
	must.NoError(t, err)
	must.Eq(t, http.StatusTooManyRequests, resp.StatusCode)
	rest, err := io.ReadAll(tlsClient)
	must.NoError(t, err)
	must.Eq(t, "", string(rest))

	slotsFree(t, a)
}

// The answer waits for the request, with TLS too, but not for long. A client
// that does not take it is closed.
func TestTooManyConns_Request(t *testing.T) {
	ci.Parallel(t)

	for _, useTLS := range []bool{false, true} {
		for _, tc := range []struct {
			name     string
			sendsAt  time.Duration // 0 is never
			answerAt time.Duration // 0 is not taken
			freeAt   time.Duration
		}{
			{"the request comes late", 900 * time.Millisecond, 900 * time.Millisecond, 1900 * time.Millisecond},
			{"no request", 0, time.Second, 2 * time.Second},
			{"the answer is not taken", 0, 0, 2 * time.Second},
		} {
			t.Run(fmt.Sprintf("%s, tls %v", tc.name, useTLS), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := newTestTooManyConns(t, 5*time.Second, 1)
					if !useTLS {
						a = newTooManyConns(nil, 5*time.Second, []byte(tooManyConnsTestResponse), 1)
					}
					start := time.Now()
					server, client := net.Pipe()
					defer client.Close()
					must.True(t, a.answer(server))
					if useTLS {
						tlsClient := tls.Client(client, &tls.Config{InsecureSkipVerify: true})
						must.NoError(t, tlsClient.Handshake())
						client = tlsClient
					}

					if tc.sendsAt > 0 {
						go func() {
							time.Sleep(tc.sendsAt)
							_, _ = io.WriteString(client, "GET / HTTP/1.1\r\n\r\n")
						}()
					}
					if tc.answerAt > 0 {
						buf := make([]byte, len(tooManyConnsTestResponse))
						_, err := io.ReadFull(client, buf)
						must.NoError(t, err)
						must.Eq(t, tooManyConnsTestResponse, string(buf))
						must.Eq(t, tc.answerAt, time.Since(start))
						_, err = client.Read(buf)
						must.ErrorIs(t, err, io.EOF)
						if useTLS { // a pipe has no end of its writes only
							must.Eq(t, tc.answerAt, time.Since(start))
						}
					}
					a.slots <- struct{}{} // the answer has ended
					must.Eq(t, tc.freeAt, time.Since(start))
				})
			})
		}
	}
}

// A client that is still sending its request gets the whole answer: the
// connection is not reset because of what was not read.
func TestTooManyConns_LongRequest(t *testing.T) {
	ci.Parallel(t)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	defer listener.Close()
	client, err := net.Dial("tcp", listener.Addr().String())
	must.NoError(t, err)
	defer client.Close()
	server, err := listener.Accept()
	must.NoError(t, err)

	const size = 100 << 10
	_, err = fmt.Fprintf(client, "PUT /v1/jobs HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n\r\n%s", size, make([]byte, size))
	must.NoError(t, err)

	a := newTooManyConns(nil, 0, []byte(tooManyConnsTestResponse), 1)
	must.True(t, a.answer(server))
	slotsFree(t, a) // the connection is closed
	must.NoError(t, client.SetDeadline(time.Now().Add(10*time.Second)))
	all, err := io.ReadAll(client)
	must.NoError(t, err)
	must.Eq(t, tooManyConnsTestResponse, string(all))
}

// No more answers are on their way than there are slots: a connection
// beyond them is closed at once, without an answer. A client that does not
// do the handshake is closed when the timeout is over, and its slot is free
// again.
func TestTooManyConns_Slots(t *testing.T) {
	ci.Parallel(t)

	const timeout = 2 * time.Second
	a := newTestTooManyConns(t, timeout, 2)

	// closedWithoutAnswer reads the end of a connection the server closed.
	closedWithoutAnswer := func(client net.Conn) {
		t.Helper()
		// a pipe whose other end is closed already refuses the deadline
		_ = client.SetReadDeadline(time.Now().Add(timeout + 10*time.Second))
		n, err := client.Read(make([]byte, 1))
		must.Eq(t, 0, n)
		must.ErrorIs(t, err, io.EOF)
	}

	// two clients that never start the handshake hold the two slots
	start := time.Now()
	var stalled [2]net.Conn
	for i := range stalled {
		server, client := net.Pipe()
		defer client.Close()
		must.True(t, a.answer(server))
		stalled[i] = client
	}

	// a third one is closed at once
	server, client := net.Pipe()
	defer client.Close()
	must.False(t, a.answer(server))
	closedWithoutAnswer(client)
	must.Less(t, timeout, time.Since(start))

	// the stalled ones when the timeout is over
	for _, client := range stalled {
		closedWithoutAnswer(client)
	}
	must.GreaterEq(t, timeout-100*time.Millisecond, time.Since(start))
	slotsFree(t, a)

	// then the next connection is answered again; its client goes away
	server, client = net.Pipe()
	must.True(t, a.answer(server))
	must.NoError(t, client.Close())
	slotsFree(t, a)
}
