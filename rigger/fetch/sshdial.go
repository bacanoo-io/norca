// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"sync"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"golang.org/x/net/proxy"
)

// go-git dials ssh with a context of its own, and the handshake of ssh has
// no deadline (plumbing/transport/ssh, dial): a host that accepts and says
// nothing would hold a fetch, and the lock of its repository, past the end
// of its context (design 12.4: every call stops when it is cancelled).
//
// What go-git does take for each call is a proxy, and the proxies of
// golang.org/x/net/proxy are found by the scheme of their URL. A fetch over
// ssh names a proxy of the scheme sshContextScheme with an ID of its own;
// that proxy dials as go-git would (proxy.Dial, which reads ALL_PROXY), with
// the context of the fetch, and closes the connection when that context
// ends, which ends the handshake and every read of the connection.

// sshContextScheme is the scheme of the URL of the proxy of a fetch over
// ssh; it reaches no network of its own.
const sshContextScheme = "rigger-ssh-context"

// sshContexts are the contexts of the fetches over ssh in progress, by the
// ID in the URL of their proxy. Entries are removed when the call ends.
var sshContexts sync.Map

// errSSHContext is the error of a dial of a fetch that is not in progress.
var errSSHContext = errors.New("the dial of ssh belongs to no fetch in progress")

func init() { //nolint:gochecknoinits // the scheme is found by golang.org/x/net/proxy, before any fetch
	proxy.RegisterDialerType(sshContextScheme, func(u *url.URL, _ proxy.Dialer) (proxy.Dialer, error) {
		return sshDialer{id: u.Host}, nil
	})
}

// sshProxy returns the proxy options of a call of go-git over url that
// make its ssh dial end with ctx, and the function that ends them; for a
// URL that is not ssh none.
func sshProxy(ctx context.Context, url string) (transport.ProxyOptions, func()) {
	if !SSHRepository(url) {
		return transport.ProxyOptions{}, func() {}
	}

	var b [16]byte

	_, _ = rand.Read(b[:]) // never fails (crypto/rand)

	id := hex.EncodeToString(b[:])
	sshContexts.Store(id, ctx)

	return transport.ProxyOptions{URL: sshContextScheme + "://" + id}, func() { sshContexts.Delete(id) }
}

// sshDialer dials for the fetch of its ID.
type sshDialer struct{ id string }

// Dial is DialContext without a context of its own.
func (d sshDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

// DialContext dials addr with the context of the fetch, and closes the
// connection when that context ends. go-git's own context ends the dial
// too.
func (d sshDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	v, ok := sshContexts.Load(d.id)
	if !ok {
		return nil, errSSHContext
	}

	fetchCtx, ok := v.(context.Context) // sshProxy stores contexts only
	if !ok {
		return nil, errSSHContext
	}

	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stopDial := context.AfterFunc(fetchCtx, cancel)
	defer stopDial()

	conn, err := proxy.Dial(dialCtx, network, addr)
	if err != nil {
		return nil, err
	}

	stop := context.AfterFunc(fetchCtx, func() { _ = conn.Close() })

	return &sshConn{Conn: conn, stop: stop}, nil
}

// sshConn is a connection that is closed when the context of its fetch
// ends.
type sshConn struct {
	net.Conn

	stop func() bool
}

// Close closes the connection.
func (c *sshConn) Close() error {
	c.stop()

	return c.Conn.Close()
}
