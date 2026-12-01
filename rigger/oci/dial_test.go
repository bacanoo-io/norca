// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oci

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// dialTestTimeout bounds a dial of a test that is not refused.
const dialTestTimeout = 5 * time.Second

// The address the client dials is checked, not only the name: a name of
// the DNS that resolves to this machine, a link-local address (the metadata
// service of a cloud) or a private one is not dialled for a registry that is
// not there itself. The registry itself is dialled wherever it is.
func TestClient_DialGuard(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer ln.Close() //nolint:errcheck // a test listener

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			_ = conn.Close()
		}
	}()

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	local := "localhost:" + port

	tests := []struct {
		name     string
		registry string
		// scope is what the client knows of the registry's address.
		scope   addrScope
		addr    string
		refused bool
	}{
		{name: "a name that resolves to this machine", registry: "registry.example.com:443", scope: scopePublic, addr: local, refused: true},
		{name: "link-local", registry: "registry.example.com:443", scope: scopePublic, addr: "169.254.169.254:80", refused: true},
		{name: "private", registry: "registry.example.com:443", scope: scopePublic, addr: "10.0.0.1:443", refused: true},
		{name: "link-local from a private registry", registry: "registry.corp:443", scope: scopePrivate, addr: "169.254.169.254:80", refused: true},
		{name: "the registry itself", registry: local, scope: scopePublic, addr: local},
		{name: "a registry of this machine", registry: "127.0.0.1:5000", scope: scopeMachine, addr: local},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewClient()
			c.scopes[tt.registry] = tt.scope

			ctx, cancel := context.WithTimeout(withRegistry(t.Context(), tt.registry), dialTestTimeout)
			defer cancel()

			conn, err := c.dialContext(ctx, "tcp", tt.addr)
			if conn != nil {
				_ = conn.Close()
			}

			if refused := errors.Is(err, errNearer); refused != tt.refused {
				t.Errorf("dialContext(%s) for %s = %v, want refused %v", tt.addr, tt.registry, err, tt.refused)
			}
		})
	}
}

// listen starts a listener on 127.0.0.1 that accepts and closes every
// connection until the test ends, and returns its address.
func listen(t *testing.T) string {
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

			_ = conn.Close()
		}
	}()

	return ln.Addr().String()
}

// The scope of a registry is that of a connection to it, not of an address
// a dial tried: a dial that fails (a fallback address of the registry, an
// answer of the DNS that changed) does not make it nearer; and once a
// registry was reached far away, a later connection nearer does not make
// it so either (review 2026-12-01 round 2 C5).
func TestClient_RegistryScopeOfConnections(t *testing.T) {
	t.Parallel()

	open := listen(t)
	_, port, _ := net.SplitHostPort(open)

	closedLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	closed := closedLn.Addr().String()
	_ = closedLn.Close()

	tests := []struct {
		name     string
		registry string
		// known is the scope the client knows of the registry before, none
		// when unset.
		known *addrScope
	}{
		{name: "a dial that fails", registry: closed},
		{name: "a nearer connection after a public one", registry: open, known: new(scopePublic)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewClient()
			if tt.known != nil {
				c.scopes[tt.registry] = *tt.known
			}

			ctx, cancel := context.WithTimeout(withRegistry(t.Context(), tt.registry), dialTestTimeout)
			defer cancel()

			if conn, err := c.dialContext(ctx, "tcp", tt.registry); err == nil {
				_ = conn.Close()
			}

			// Another name of this machine, where the registry may lead
			// only when it is there itself.
			conn, err := c.dialContext(ctx, "tcp", "localhost:"+port)
			if conn != nil {
				_ = conn.Close()
			}

			if !errors.Is(err, errNearer) {
				t.Errorf("dialContext(localhost:%s) for %s = %v, want refused", port, tt.registry, err)
			}
		})
	}
}

// get sends a GET of target for a request of the registry, through the
// client of c, and reads the answer to its end (its connection goes back to
// the pool).
func get(t *testing.T, c *Client, registry, target string) error {
	t.Helper()

	req, err := http.NewRequestWithContext(withRegistry(t.Context(), registry), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}

	_, _ = io.Copy(io.Discard, resp.Body)

	return resp.Body.Close()
}

// A connection kept open for one registry is not used for another: a
// registry on the internet that leads the client to a host of this machine
// or of a private network the client has a connection to (of a registry
// there) gets the dial check, not the connection (review 2026-12-01 round
// 2 C6).
func TestClient_NoConnectionOfAnotherRegistry(t *testing.T) {
	t.Parallel()

	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer local.Close()

	c := NewClient()
	near := strings.TrimPrefix(local.URL, "http://")
	far := testRegistry + ":443"
	c.scopes[far] = scopePublic

	if err := get(t, c, near, local.URL+"/v2/"); err != nil {
		t.Fatalf("the registry of this machine: %v", err)
	}

	if err := get(t, c, far, local.URL+"/v2/"); !errors.Is(err, errNearer) {
		t.Errorf("a request of %s to %s = %v, want refused", far, local.URL, err)
	}
}
