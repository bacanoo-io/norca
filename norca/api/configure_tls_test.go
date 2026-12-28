// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"crypto/tls"
	"net/http"
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

func TestConfigureTLS_OwnHTTPClient(t *testing.T) {
	testutil.Parallel(t)

	conf := &TLSConfig{TLSServerName: "server.global.norca"}

	// These have no place for the configuration.
	must.ErrorContains(t, ConfigureTLS(&http.Client{}, conf), "needs an *http.Transport")
	must.ErrorContains(t, ConfigureTLS(&http.Client{Transport: roundTripper(nil)}, conf), "needs an *http.Transport")
	must.ErrorContains(t, ConfigureTLS(&http.Client{Transport: (*http.Transport)(nil)}, conf), "needs an *http.Transport")

	// A transport without a TLS configuration gets one.
	transport := &http.Transport{}
	must.NoError(t, ConfigureTLS(&http.Client{Transport: transport}, conf))
	must.Eq(t, "server.global.norca", transport.TLSClientConfig.ServerName)
	must.Eq(t, uint16(tls.VersionTLS12), transport.TLSClientConfig.MinVersion)
}
