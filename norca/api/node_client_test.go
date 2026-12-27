// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// tlsNode is a node whose certificate has only the DNS name. It returns the
// lookup of the node, and the certificate as PEM.
func tlsNode(t *testing.T, name string, handler http.HandlerFunc) (nodeLookup, []byte) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "node"}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	must.NoError(t, err)

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return func(string, *QueryOptions) (*Node, *QueryMeta, error) {
		return &Node{ID: "n", Status: "ready", HTTPAddr: strings.TrimPrefix(srv.URL, "https://"), TLSEnabled: true}, nil, nil
	}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// A direct connection to a node expects the certificate of a client node of the
// region, whatever name the client expects of the agent it talks to.
func TestClient_NodeClientServerName(t *testing.T) {
	testutil.Parallel(t)

	node, ca := tlsNode(t, "client.eu.norca", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/exec") {
			http.Error(w, "reached", http.StatusTeapot)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	tlsConfig := &TLSConfig{CACertPEM: ca, TLSServerName: "server.eu.norca"}
	own := defaultHttpClient()
	must.NoError(t, ConfigureTLS(own, tlsConfig))

	for name, conf := range map[string]*Config{
		"TLS configuration": {Address: "https://127.0.0.1:1", Region: "eu", TLSConfig: tlsConfig},
		"own HTTP client":   {Address: "https://127.0.0.1:1", Region: "eu", HttpClient: own},
	} {
		for _, timeout := range []time.Duration{-1, 5 * time.Second} {
			t.Run(name+" "+timeout.String(), func(t *testing.T) {
				c, err := NewClient(conf)
				must.NoError(t, err)
				nodeClient, err := c.getNodeClientImpl("n", timeout, nil, node)
				must.NoError(t, err)

				var stats HostStats
				_, err = nodeClient.Raw().Query("/v1/client/stats", &stats, nil)
				must.NoError(t, err)
				_, _, err = nodeClient.websocket("/v1/client/allocation/a/exec", nil)
				must.ErrorContains(t, err, "418")

				// The client itself still expects the name of the agent.
				must.Eq(t, "server.eu.norca", c.httpClient.Transport.(*http.Transport).TLSClientConfig.ServerName)
			})
		}
	}
}

// The timeout is that of the connection to the node only, and what the caller
// set in the transport stays.
func TestClient_NodeClientTransport(t *testing.T) {
	testutil.Parallel(t)

	own := &http.Transport{MaxConnsPerHost: 3, WriteBufferSize: 100}
	c, err := NewClient(&Config{Address: "http://127.0.0.1:1", Region: "eu", HttpClient: &http.Client{Transport: own, Timeout: time.Minute}})
	must.NoError(t, err)
	nodeClient, err := c.getNodeClientImpl("n", time.Second, nil, func(string, *QueryOptions) (*Node, *QueryMeta, error) {
		return &Node{ID: "n", Status: "ready", HTTPAddr: "127.0.0.1:2"}, nil, nil
	})
	must.NoError(t, err)

	transport := nodeClient.httpClient.Transport.(*http.Transport)
	must.Eq(t, 3, transport.MaxConnsPerHost)
	must.Eq(t, 100, transport.WriteBufferSize)
	must.NotNil(t, transport.DialContext)
	must.Eq(t, time.Minute, nodeClient.httpClient.Timeout)
	must.Nil(t, own.DialContext)
}
