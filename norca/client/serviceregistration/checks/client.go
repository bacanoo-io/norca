// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package checks

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/helper/useragent"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-cleanhttp"
	"github.com/hashicorp/go-hclog"
	"oss.indeed.com/go/libtime"
)

const (
	// maxTimeoutHTTP is a fail-safe value for the HTTP client, ensuring a Nomad
	// Client does not leak goroutines hanging on to unresponsive endpoints.
	maxTimeoutHTTP = 10 * time.Minute

	// maxRedirects is the number of redirects that an HTTP check follows.
	maxRedirects = 10
)

// Checker executes a check given an allocation-specific context, and produces
// a resulting structs.CheckQueryResult
type Checker interface {
	Do(context.Context, *QueryContext, *Query) *structs.CheckQueryResult
}

// New creates a new Checker capable of executing HTTP and TCP checks.
func New(log hclog.Logger) Checker {
	c := &checker{
		log:         log.Named("checks"),
		httpClients: make(map[httpClientKind]*http.Client),
		clock:       libtime.SystemClock(),
	}
	for _, target := range []target{ownAddress, customAddress, customAddressOfHost} {
		for _, insecure := range []bool{false, true} {
			c.httpClients[httpClientKind{target, insecure}] = newHTTPClient(target, insecure)
		}
	}
	return c
}

// target says which addresses a check may connect to.
type target int

const (
	// ownAddress is an address that the client has worked out itself. It may
	// be a loopback one: that of a node in development mode is.
	ownAddress target = iota

	// customAddress is the address field of a service.
	customAddress

	// customAddressOfHost is the address field of a service in a group with
	// the network of the host.
	customAddressOfHost
)

// dialer returns the dialer for connections to the target. It checks the
// address that is connected to, as a host name may resolve to any.
func (t target) dialer() *net.Dialer {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if t != ownAddress {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			addr, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			return structs.ValidateServiceAddress(addr.Addr(), t == customAddressOfHost)
		}
	}
	return dialer
}

// httpClientKind names a client for HTTP checks. Each has connections of its
// own: one that is kept open may only be used again by a check that could have
// opened it.
type httpClientKind struct {
	target   target
	insecure bool // tls_skip_verify (Norca)
}

func newHTTPClient(t target, insecure bool) *http.Client {
	transport := cleanhttp.DefaultPooledTransport()
	transport.DialContext = t.dialer().DialContext

	// A check goes to the service itself. The proxy in the environment of the
	// agent is there for downloads: it would answer in place of the service,
	// and get the headers of the check.
	transport.Proxy = nil

	if insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // #nosec G402 -- asked for by tls_skip_verify
	}
	return &http.Client{
		Transport:     transport,
		Timeout:       maxTimeoutHTTP,
		CheckRedirect: checkRedirect,
	}
}

// checkRedirect follows a redirect only within the service. One to another
// host or port says nothing about the service: the redirect itself is the
// answer to the check then, and a success like any other below 400.
//
// The step from http to https is the exception, as a service has another port
// for it.
func checkRedirect(next *http.Request, via []*http.Request) error {
	last := via[len(via)-1].URL
	toHTTPS := last.Scheme == "http" && next.URL.Scheme == "https"
	if !strings.EqualFold(next.URL.Hostname(), last.Hostname()) ||
		(port(next.URL) != port(last) && !toHTTPS) {
		return http.ErrUseLastResponse
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}

// port returns the port of u, also if it is that of its scheme.
func port(u *url.URL) string {
	switch {
	case u.Port() != "":
		return u.Port()
	case u.Scheme == "https":
		return "443"
	default:
		return "80"
	}
}

type checker struct {
	log         hclog.Logger
	clock       libtime.Clock
	httpClients map[httpClientKind]*http.Client
}

func (c *checker) now() int64 {
	return c.clock.Now().UTC().Unix()
}

// Do will execute the Query given the QueryContext and produce a structs.CheckQueryResult
func (c *checker) Do(ctx context.Context, qc *QueryContext, q *Query) *structs.CheckQueryResult {
	var qr *structs.CheckQueryResult

	timeout, cancel := context.WithTimeout(ctx, q.Timeout)
	defer cancel()

	switch q.Type {
	case structs.ServiceCheckHTTP:
		qr = c.checkHTTP(timeout, qc, q)
	case structs.ServiceCheckTCP:
		qr = c.checkTCP(timeout, qc, q)
	default:
		qr = &structs.CheckQueryResult{
			Mode:      q.Mode,
			Timestamp: c.now(),
			Status:    structs.CheckFailure,
			Output:    fmt.Sprintf("nomad: unsupported check type %q", q.Type),
		}
	}

	qr.ID = qc.ID
	qr.Group = qc.Group
	qr.Task = qc.Task
	qr.Service = qc.Service
	qr.Check = qc.Check
	return qr
}

// resolve the address to use when executing Query given a QueryContext, and
// where a connection to it may go
func address(qc *QueryContext, q *Query) (string, target, error) {
	mode := q.AddressMode
	if mode == "" { // determine resolution for check address
		if qc.CustomAddress != "" {
			// if the service is using a custom address, enable the check to
			// inherit that custom address
			mode = structs.AddressModeAuto
		} else {
			// otherwise a check defaults to the host address
			mode = structs.AddressModeHost
		}
	}

	label := q.PortLabel
	if label == "" {
		label = qc.ServicePortLabel
	}

	status, err := qc.NetworkStatus.NetworkStatus().ForAddressFamily(qc.ServiceAddressFamily)
	if err != nil {
		return "", 0, err
	}
	addr, port, err := serviceregistration.GetAddress(
		qc.CustomAddress, // custom address
		mode,             // check address mode
		label,            // port label
		qc.Networks,      // allocation networks
		nil,              // driver network (not supported)
		qc.Ports,         // ports
		status,           // allocation network status
	)
	if err != nil {
		return "", 0, err
	}
	if port > 0 {
		addr = net.JoinHostPort(addr, strconv.Itoa(port))
	}

	switch {
	case mode != structs.AddressModeAuto || qc.CustomAddress == "":
		return addr, ownAddress, nil
	case qc.HostNetwork:
		return addr, customAddressOfHost, nil
	default:
		return addr, customAddress, nil
	}
}

func (c *checker) checkTCP(ctx context.Context, qc *QueryContext, q *Query) *structs.CheckQueryResult {
	qr := &structs.CheckQueryResult{
		Mode:      q.Mode,
		Timestamp: c.now(),
		Status:    structs.CheckPending,
	}

	addr, target, err := address(qc, q)
	if err != nil {
		qr.Output = err.Error()
		qr.Status = structs.CheckFailure
		return qr
	}

	conn, err := target.dialer().DialContext(ctx, "tcp", addr)
	if err != nil {
		qr.Output = err.Error()
		qr.Status = structs.CheckFailure
		return qr
	}
	_ = conn.Close()

	qr.Output = "nomad: tcp ok"
	qr.Status = structs.CheckSuccess
	return qr
}

func (c *checker) checkHTTP(ctx context.Context, qc *QueryContext, q *Query) *structs.CheckQueryResult {
	qr := &structs.CheckQueryResult{
		Mode:      q.Mode,
		Timestamp: c.now(),
		Status:    structs.CheckPending,
	}

	addr, target, err := address(qc, q)
	if err != nil {
		qr.Output = err.Error()
		qr.Status = structs.CheckFailure
		return qr
	}

	// an interpolated path may name another target only now
	relative, err := structs.ParseCheckPath(q.Path)
	if err != nil {
		qr.Output = err.Error()
		qr.Status = structs.CheckFailure
		return qr
	}

	base := url.URL{
		Scheme: q.Protocol,
		Host:   addr,
	}
	u := base.ResolveReference(relative).String()

	request, err := http.NewRequest(q.Method, u, nil)
	if err != nil {
		qr.Output = fmt.Sprintf("nomad: %s", err.Error())
		qr.Status = structs.CheckFailure
		return qr
	}

	for header, values := range q.Headers {
		for _, value := range values {
			request.Header.Add(header, value)
		}
	}

	if len(request.Header.Get(useragent.Header)) == 0 {
		request.Header.Set(useragent.Header, useragent.String())
	}

	request.Host = request.Header.Get("Host")
	request.Body = io.NopCloser(strings.NewReader(q.Body))
	request = request.WithContext(ctx)

	result, err := c.httpClients[httpClientKind{target, q.TLSSkipVerify}].Do(request)
	if err != nil {
		qr.Output = fmt.Sprintf("nomad: %s", err.Error())
		qr.Status = structs.CheckFailure
		return qr
	}
	defer func() {
		_ = result.Body.Close()
	}()

	// match the result status code to the http status code
	qr.StatusCode = result.StatusCode

	switch {
	case result.StatusCode == http.StatusOK:
		qr.Status = structs.CheckSuccess
		// The check output is ignored on success to prevent users from relying
		// on their content since querying service check results is an
		// expensive operation.
		qr.Output = "nomad: http ok"
		return qr
	case result.StatusCode < http.StatusBadRequest:
		qr.Status = structs.CheckSuccess
	default:
		qr.Status = structs.CheckFailure
	}

	// status code was not 200; read the response body and set that as the
	// check result output content
	qr.Output = limitRead(result.Body)

	return qr
}

const (
	// outputSizeLimit is the maximum number of bytes to read and store of an http
	// check output. Set to 3kb which fits in 1 page with room for other fields.
	outputSizeLimit = 3 * 1024
)

func limitRead(r io.Reader) string {
	b := make([]byte, 0, outputSizeLimit)
	output := bytes.NewBuffer(b)
	limited := io.LimitReader(r, outputSizeLimit)
	if _, err := io.Copy(output, limited); err != nil {
		return fmt.Sprintf("nomad: %s", err.Error())
	}
	return output.String()
}
