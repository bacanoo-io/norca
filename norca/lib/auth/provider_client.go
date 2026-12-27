// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package auth

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/hashicorp/go-cleanhttp"
)

const (
	// ProviderTimeout is how long one request to an identity provider may
	// take, with its answer.
	ProviderTimeout = 30 * time.Second

	// maxProviderAnswer is the largest answer of an identity provider that is
	// read. A key set or the claims of a user have a few KiB.
	maxProviderAnswer = 1 << 20
)

// NewProviderClient returns the HTTP client for an identity provider whose
// certificate is signed by one of the CAs in caPEM, or by one of the system
// when that is empty.
func NewProviderClient(caPEM string) (*http.Client, error) {
	transport := cleanhttp.DefaultPooledTransport()
	if caPEM != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(caPEM)) {
			return nil, errors.New("could not parse the CA certificate of the identity provider")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	client := &http.Client{Transport: transport}
	LimitProviderClient(client)
	return client, nil
}

// LimitProviderClient sets the limits of the requests to an identity provider,
// of time and of the size of the answer. Without them, a provider that stands
// still keeps a goroutine and a connection for each login, and one that sends
// without an end fills the memory.
func LimitProviderClient(client *http.Client) {
	client.Timeout = ProviderTimeout
	client.Transport = &limitedTransport{base: client.Transport, max: maxProviderAnswer}
}

// limitedTransport fails the reading of an answer after max bytes.
type limitedTransport struct {
	base http.RoundTripper
	max  int64
}

func (t *limitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &limitedBody{ReadCloser: resp.Body, left: t.max, max: t.max}
	return resp, nil
}

// CloseIdleConnections is what http.Client.CloseIdleConnections calls.
func (t *limitedTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

type limitedBody struct {
	io.ReadCloser
	left, max int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	// One byte more than allowed tells a larger answer from one that ends
	// at the limit.
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.ReadCloser.Read(p)
	if int64(n) > b.left {
		n = int(b.left)
		err = fmt.Errorf("the answer of the identity provider is larger than %d bytes", b.max)
	}
	b.left -= int64(n)
	return n, err
}
