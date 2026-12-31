// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oci

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// throughProxy is a client that asks for each registry through a proxy, with a
// login that no error may have.
func throughProxy(address string) *Client {
	c := NewClient()
	rt := c.newTransport()
	rt.Proxy = c.proxyOf(func(*http.Request) (*url.URL, error) {
		return url.Parse(strings.Replace(address, "://", "://"+robotUser+":"+secretToken+"@", 1))
	})
	c.http.Transport = rt

	return c
}

// rawProxy answers the first bytes of each connection with an answer.
func rawProxy(t *testing.T, answer string) string {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			go func() {
				defer conn.Close() //nolint:errcheck // a test server

				if _, err := conn.Read(make([]byte, 4096)); err != nil {
					return
				}

				_, _ = io.WriteString(conn, answer)
				_ = conn.(*net.TCPConn).CloseWrite() //nolint:errcheck,forcetypeassert // the type of a TCP listener
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()

	return ln.Addr().String()
}

// Who has a wrong proxy must not look for the fault at the registry.
func TestClient_ErrorOfTheProxy(t *testing.T) {
	t.Parallel()

	status := func(status string) string {
		return "http://" + rawProxy(t, "HTTP/1.1 "+status+"\r\nContent-Length: 0\r\nProxy-Authenticate: Basic realm="+secretToken+"\r\n\r\n")
	}

	tests := []struct {
		name     string
		proxy    string
		registry string
		expected string
		dial     bool
	}{
		{name: "a login", proxy: status("407 " + secretToken), expected: "the proxy asks for a login"},
		{name: "a refusal", proxy: status("403 " + secretToken), expected: "the proxy refuses the connection: 403 Forbidden"},
		{name: "an unknown status", proxy: status("499 " + secretToken), expected: "the proxy refuses the connection: 499"},
		{name: "a login for a registry without TLS", proxy: status("407 " + secretToken), registry: "127.0.0.1:1", expected: "407 Proxy Authentication Required"},
		{name: "nothing listens", proxy: "http://127.0.0.1:1", expected: "the proxy: dial tcp: ", dial: true},
		{name: "no TLS", proxy: "https://" + rawProxy(t, secretToken), expected: "the proxy: "},
		{name: "SOCKS where nothing listens", proxy: "socks5://127.0.0.1:1", expected: "the proxy: dial tcp: ", dial: true},
		{name: "SOCKS that refuses the login", proxy: "socks5://" + rawProxy(t, "\x05\xff"), expected: "the proxy: it refuses the connection"},
		{name: "SOCKS that ends", proxy: "socks5://" + rawProxy(t, "\x05"), expected: "the proxy: "},
		{name: "an address that is none", proxy: "http://127.0.0.1:x" + secretToken, expected: errProxyAddress.Error()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			registry := testRegistry
			if tt.registry != "" {
				registry = tt.registry
			}

			_, _, err := throughProxy(tt.proxy).Resolve(t.Context(), registry+"/"+image, "1.0.0")
			checkErrors(t, map[string]error{"Resolve": err})

			text := fmt.Sprint(err)
			if !strings.Contains(text, tt.expected) || !strings.Contains(text, registry) || !errors.Is(err, ErrRegistry) {
				t.Errorf("Resolve() = %s, want %q", text, tt.expected)
			}

			if u, _ := url.Parse(tt.proxy); u != nil && strings.Contains(text, u.Host) && u.Host != registry {
				t.Errorf("Resolve() = %s, with the address of the proxy", text)
			}

			op := (*net.OpError)(nil)
			if failed := errors.As(err, &op) && op.Op == "dial"; failed != tt.dial {
				t.Errorf("Resolve() = %#v: it says that a dial failed: %v, want %v", err, failed, tt.dial)
			}
		})
	}
}
