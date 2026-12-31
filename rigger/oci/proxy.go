// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oci

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

// The errors of a proxy say that it is the proxy, so that nobody looks for the
// fault at the registry. They do not name its address, which can have a login,
// and do not repeat what it answers, as it gets that login.

// The Op of a net.OpError of net/http for a proxy: of the connection to it, and
// of what a SOCKS proxy answers.
const (
	opProxy = "proxyconnect"
	opSocks = "socks connect"
)

// errProxyAddress is the error of a proxy setting that can't be read.
var errProxyAddress = errors.New("the address of the proxy in the environment is not valid")

// errProxyRefuses is the error of a SOCKS proxy that does not connect.
var errProxyRefuses = errors.New("it refuses the connection")

// refusalError is the status with which a proxy refuses a connection.
type refusalError int

func (e refusalError) Error() string {
	if e == http.StatusProxyAuthRequired {
		return "the proxy asks for a login"
	}

	return "the proxy refuses the connection: " + statusError(e).Error()
}

// proxyAnswer reads the answer of a proxy to a request for a connection
// (http.Transport.OnProxyConnectResponse).
func proxyAnswer(_ context.Context, _ *url.URL, _ *http.Request, answer *http.Response) error {
	if answer.StatusCode != http.StatusOK {
		return refusalError(answer.StatusCode)
	}

	return nil
}

// proxyOf is find for a transport of the client, which records the proxies it
// uses (dialContext).
func (c *Client) proxyOf(find func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		u, err := find(req)
		if err != nil {
			return nil, errProxyAddress
		}

		if u != nil {
			c.proxies.Store(dialAddr(u), true)
		}

		return u, nil
	}
}
