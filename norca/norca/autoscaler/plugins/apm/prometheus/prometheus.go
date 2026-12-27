// Copyright IBM Corp. 2020, 2025
// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Ported from Nomad Autoscaler v0.6.0 plugins/builtin/apm/prometheus/plugin/prometheus.go.
// Modified: the default transport is cloned instead of being
// mutated, as it is shared inside the server process.

package prometheus

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/prometheus/client_golang/api"
)

// maxAnswerSize is the largest answer that is read (Norca). The client takes the
// whole answer into memory, and the query of a policy decides its size. A series
// of maxQueryPoints points has half a megabyte.
const maxAnswerSize = 2 << 20

// limitedBody is the body of an answer that fails when it is longer than
// maxAnswerSize.
type limitedBody struct {
	io.ReadCloser
	left int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.left+1)])
	if int64(n) > b.left {
		return 0, fmt.Errorf("the answer is larger than %d MiB, use a query that gives one series", maxAnswerSize>>20)
	}
	b.left -= int64(n)
	return n, err
}

// pluginRoundTripper is used to configure the Prometheus HTTP client.
type pluginRoundTripper struct {
	headers           map[string]string
	basicAuthUser     string
	basicAuthPassword string

	// origin is the scheme, host and port of the configured address. The
	// headers and the password go there only, not where a redirect leads.
	origin string

	rt http.RoundTripper
}

// newPluginRoudTripper returns a new pluginRoundTripper configured based on
// configuration values set for the plugin.
func newPluginRoudTripper(config map[string]string, tlsConfig *tls.Config) *pluginRoundTripper {
	username := config[configKeyBasicAuthUser]
	password := config[configKeyBasicAuthPassword]

	headers := make(map[string]string)
	for k, v := range config {
		if strings.HasPrefix(k, configKeyHeadersPrefix) {
			header := strings.TrimPrefix(k, configKeyHeadersPrefix)
			headers[header] = v
		}
	}

	defaultRoudTripper := api.DefaultRoundTripper.(*http.Transport).Clone()
	defaultRoudTripper.TLSClientConfig = tlsConfig

	var origin string
	if address, err := url.Parse(config[configKeyAddress]); err == nil {
		origin = originOf(address)
	}

	return &pluginRoundTripper{
		origin:            origin,
		headers:           headers,
		basicAuthUser:     username,
		basicAuthPassword: password,
		rt:                defaultRoudTripper,
	}
}

// originOf returns the scheme, host and port of a URL.
func originOf(u *url.URL) string {
	scheme, port := strings.ToLower(u.Scheme), u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

func (rt *pluginRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// (Norca) The request is not changed: http.Client makes the request of a
	// redirect from it.
	req = req.Clone(req.Context())
	if originOf(req.URL) == rt.origin {
		for header, value := range rt.headers {
			req.Header.Add(header, value)
		}
		if (rt.basicAuthUser != "" || rt.basicAuthPassword != "") && req.Header.Get("Authorization") == "" {
			req.SetBasicAuth(rt.basicAuthUser, rt.basicAuthPassword)
		}
	} else {
		// It has the query part of the configured address, which can hold a key.
		req.Header.Del("Referer")
	}

	resp, err := rt.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &limitedBody{ReadCloser: resp.Body, left: maxAnswerSize}
	return resp, nil
}
