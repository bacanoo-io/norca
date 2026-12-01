// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oci

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// addrScope is how near to this machine an address is. A registry may lead
// the client (a redirect, an upload, its token service) to an address no
// nearer than its own: a registry on the internet not to a private network,
// and none but one of this machine or its link to the link-local addresses
// (the metadata service of a cloud) or to this machine. What such a service
// answers would go back to the registry as a token.
type addrScope int

const (
	scopePublic addrScope = iota
	scopePrivate
	scopeLink
	scopeMachine
)

// IPv6 prefixes that carry an IPv4 address: the well-known prefix of NAT64
// (RFC 6052), whose last 32 bits are the address, and 6to4 (RFC 3056),
// whose bits 16 to 48 are.
var (
	nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour   = netip.MustParsePrefix("2002::/16")
)

// nonGlobal are prefixes that net/netip does not call private and that are
// no public addresses (RFC 6890): the shared address space of carriers
// (Alibaba Cloud has its metadata service at 100.100.100.200), the
// protocol assignments of IANA, the benchmark networks, and the NAT64 of a
// network (RFC 8215), which may lead anywhere in it.
var nonGlobal = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// scopeOf is the scope of an address: of the IPv4 address it carries, when
// it is IPv4-mapped, NAT64 or 6to4.
func scopeOf(a netip.Addr) addrScope {
	a = embeddedIPv4(a.Unmap())

	switch {
	case a.IsLoopback() || a.IsUnspecified():
		return scopeMachine
	case a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast():
		return scopeLink
	case a.IsPrivate() || slices.ContainsFunc(nonGlobal, func(p netip.Prefix) bool { return p.Contains(a) }):
		return scopePrivate
	default:
		return scopePublic
	}
}

// embeddedIPv4 is the IPv4 address a NAT64 or 6to4 address carries, a
// itself for any other.
func embeddedIPv4(a netip.Addr) netip.Addr {
	b := a.As16()

	switch {
	case nat64Prefix.Contains(a):
		return netip.AddrFrom4([4]byte(b[12:16]))
	case sixToFour.Contains(a):
		return netip.AddrFrom4([4]byte(b[2:6]))
	default:
		return a
	}
}

// errNearer is the error of a registry that leads the client to an address
// nearer to this machine than its own.
var errNearer = errors.New("a registry leads to an address nearer to this machine than its own")

// maxScopes bounds the registries a client keeps the scope of; past that
// bound it starts again with none, and a registry is public until it is
// dialled.
const maxScopes = 256

// registryKey is the key of the context value of a request: the address
// (host:port) of the registry it is for.
type registryKey struct{}

// withRegistry is ctx of a request for the registry at addr.
func withRegistry(ctx context.Context, addr string) context.Context {
	return context.WithValue(ctx, registryKey{}, addr)
}

// registryAddr is the address the client dials for a registry host.
func registryAddr(host string) string {
	u, err := url.Parse(baseURL(host))
	if err != nil {
		return host
	}

	return dialAddr(u)
}

// dialAddr is the address net/http dials for a URL: its host and its port,
// the default of its scheme when it has none.
func dialAddr(u *url.URL) string {
	port := "80"

	switch strings.ToLower(u.Scheme) {
	case "https":
		port = "443"
	case "socks5", "socks5h":
		port = "1080"
	}

	return net.JoinHostPort(strings.ToLower(u.Hostname()), cmp.Or(u.Port(), port))
}

// newTransport is the transport of a client: that of net/http, with a
// dialer that checks the address it dials (dialContext). A proxy is dialled
// as it is: what it connects to the client can't see, and the names are
// still checked (mayBeLocal).
func (c *Client) newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck,forcetypeassert // the type of net/http
	t.Proxy = func(req *http.Request) (*url.URL, error) {
		u, err := http.ProxyFromEnvironment(req)
		if u != nil {
			c.proxies.Store(dialAddr(u), true)
		}

		return u, err
	}
	t.DialContext = c.dialContext

	return t
}

// registryTransports is the transport of a client: one of newTransport per
// registry (withRegistry). A transport keeps connections open for the next
// request, which it does not dial: a connection of one registry, to a host
// of this machine or of a private network, would serve a request of another
// registry, on the internet, that leads there, without the check of
// dialContext.
type registryTransports struct {
	c *Client

	mu sync.Mutex
	m  map[string]*http.Transport
}

// RoundTrip sends a request through the transport of its registry.
func (r *registryTransports) RoundTrip(req *http.Request) (*http.Response, error) {
	registry, _ := req.Context().Value(registryKey{}).(string)

	return r.of(registry).RoundTrip(req)
}

// of returns the transport of a registry, new for the first request of it.
// Past maxScopes registries it starts again with none.
func (r *registryTransports) of(registry string) *http.Transport {
	r.mu.Lock()
	defer r.mu.Unlock()

	if t, ok := r.m[registry]; ok {
		return t
	}

	if len(r.m) >= maxScopes {
		for _, t := range r.m {
			t.CloseIdleConnections()
		}

		clear(r.m)
	}

	t := r.c.newTransport()
	r.m[registry] = t

	return t
}

// CloseIdleConnections closes the connections the transports keep open
// (http.Client.CloseIdleConnections).
func (r *registryTransports) CloseIdleConnections() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, t := range r.m {
		t.CloseIdleConnections()
	}
}

// dialContext dials addr for a request of a registry (withRegistry): the
// registry itself at any address, which it records the scope of once it is
// connected (recordRegistry), and any other host at an address no nearer
// than the registry's.
func (c *Client) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}

	registry, ok := ctx.Value(registryKey{}).(string)
	if _, proxy := c.proxies.Load(addr); !ok || proxy {
		return d.DialContext(ctx, network, addr)
	}

	if strings.EqualFold(addr, registry) {
		conn, err := d.DialContext(ctx, network, addr)
		if err == nil {
			c.recordRegistry(registry, conn.RemoteAddr())
		}

		return conn, err
	}

	d.Control = func(_, address string, _ syscall.RawConn) error {
		return c.checkDial(registry, addr, address)
	}

	return d.DialContext(ctx, network, addr)
}

// recordRegistry records the scope of a connection to a registry: that of
// the address it reached, not of one a dial only tried (a fallback address,
// an answer of the DNS that changed). The scope only grows farther: a
// registry reached on the internet stays there, whatever address a later
// connection reaches.
func (c *Client) recordRegistry(registry string, remote net.Addr) {
	tcp, ok := remote.(*net.TCPAddr)
	if !ok {
		return
	}

	scope := scopeOf(tcp.AddrPort().Addr())

	c.mu.Lock()
	defer c.mu.Unlock()

	known, ok := c.scopes[registry]
	if ok {
		scope = min(scope, known)
	} else if len(c.scopes) >= maxScopes {
		clear(c.scopes)
	}

	c.scopes[registry] = scope
}

// checkDial checks the address a dial of addr, which is not the registry,
// resolved to, for a request of the registry at registry.
func (c *Client) checkDial(registry, addr, address string) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: the address %q: %w", ErrRegistry, address, err)
	}

	scope := scopeOf(ap.Addr())

	c.mu.Lock()
	defer c.mu.Unlock()

	if scope > c.scopes[registry] {
		return fmt.Errorf("%w: %w: %s leads to %s, which is %s", ErrRegistry, errNearer, registry, addr, ap.Addr())
	}

	return nil
}

// noRedirect is the CheckRedirect of a request that does not follow a
// redirect: the client gets the redirect as the answer.
func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}
