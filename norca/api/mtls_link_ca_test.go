// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// TestMTLS_LinkCA checks the paths, methods and bodies of the link CA calls
// the deployer drives: request, install and status.
func TestMTLS_LinkCA(t *testing.T) {
	testutil.Parallel(t)

	notAfter := time.Date(2028, 12, 17, 10, 0, 0, 0, time.UTC)
	notBefore := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	var (
		lock    sync.Mutex
		calls   []string
		install map[string]string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/mtls/link-ca/request":
			w.Header().Set("X-Nomad-Index", "7")
			_ = json.NewEncoder(w).Encode(map[string]any{"CSR": "csr-pem", "DroppedIntermediate": r.URL.Query().Get("force") == "true"})
		case "/v1/mtls/link-ca":
			must.NoError(t, json.NewDecoder(r.Body).Decode(&install))
			w.Header().Set("X-Nomad-Index", "8")
			_, _ = w.Write([]byte("{}"))
		case "/v1/mtls/link-ca/status":
			w.Header().Set("X-Nomad-Index", "8")
			_ = json.NewEncoder(w).Encode(&MTLSLinkCAStatus{
				TrustDomain: "us-east.link", Installed: true, NotAfter: notAfter, NotBefore: notBefore,
				RootFingerprint: "abcd", Pending: true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(&Config{Address: srv.URL})
	must.NoError(t, err)
	m := c.MTLS()

	csr, err := m.LinkCARequest(nil)
	must.NoError(t, err)
	must.Eq(t, "csr-pem", csr)

	forced, err := m.LinkCARequestOpts(&LinkCARequestOptions{Force: true}, &WriteOptions{Region: "us-east"})
	must.NoError(t, err)
	must.Eq(t, LinkCARequestResponse{CSR: "csr-pem", DroppedIntermediate: true}, *forced)

	must.NoError(t, m.LinkCAInstall("cert-pem", "root-pem", &WriteOptions{Region: "us-east"}))

	status, err := m.LinkCAStatus(nil)
	must.NoError(t, err)
	must.Eq(t, MTLSLinkCAStatus{
		TrustDomain: "us-east.link", Installed: true, NotAfter: notAfter, NotBefore: notBefore,
		RootFingerprint: "abcd", Pending: true,
	}, *status)

	lock.Lock()
	defer lock.Unlock()
	must.Eq(t, map[string]string{"CertPEM": "cert-pem", "RootPEM": "root-pem"}, install)
	must.Eq(t, []string{
		"PUT /v1/mtls/link-ca/request",
		"PUT /v1/mtls/link-ca/request?force=true&region=us-east",
		"PUT /v1/mtls/link-ca?region=us-east",
		"GET /v1/mtls/link-ca/status",
	}, calls)
}
