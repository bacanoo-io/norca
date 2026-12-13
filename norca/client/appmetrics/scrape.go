// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package appmetrics

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Target is where and how one allocation's values are read.
type Target struct {
	URL     string
	Format  string
	Include map[string]struct{}
}

// TargetFor builds the target of an allocation: the address of the group's
// metrics port label on the allocation's own network. A group in bridge or
// CNI network mode is read on the allocation's address and the port's target
// port; any other group is read on the host address and port. The address of
// another allocation is never used.
func TargetFor(alloc *structs.Allocation, status *structs.AllocNetworkStatus, m *structs.TaskGroupMetrics) (Target, error) {
	if alloc == nil || m == nil {
		return Target{}, fmt.Errorf("no allocation or metrics block")
	}
	if m.Port == "" {
		return Target{}, fmt.Errorf("metrics block names no port")
	}

	var networks structs.Networks
	var ports structs.AllocatedPorts
	if alloc.AllocatedResources != nil {
		networks = alloc.AllocatedResources.Shared.Networks
		ports = alloc.AllocatedResources.Shared.Ports
	}
	if _, ok := ports.Get(m.Port); !ok {
		return Target{}, fmt.Errorf("port label %q is not allocated", m.Port)
	}

	mode := structs.AddressModeHost
	if alloc.Job != nil {
		if tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup); tg != nil && len(tg.Networks) > 0 {
			nm := tg.Networks[0].Mode
			if nm == "bridge" || strings.HasPrefix(nm, "cni/") {
				mode = structs.AddressModeAlloc
			}
		}
	}
	if mode == structs.AddressModeAlloc && (status == nil || status.Address == "") {
		return Target{}, fmt.Errorf("allocation has no network address yet")
	}

	ip, port, err := serviceregistration.GetAddress("", mode, m.Port, networks, nil, ports, status)
	if err != nil {
		return Target{}, err
	}
	if ip == "" || port <= 0 {
		return Target{}, fmt.Errorf("port label %q has no address", m.Port)
	}

	path := m.Path
	if path == "" {
		path = structs.AppMetricsDefaultPath
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	format := m.Format
	if format == "" {
		format = structs.AppMetricsFormatPrometheus
	}
	include := make(map[string]struct{}, len(m.Include))
	for _, n := range m.Include {
		include[n] = struct{}{}
	}
	u := url.URL{Scheme: "http", Host: net.JoinHostPort(ip, strconv.Itoa(port)), Path: path}
	return Target{URL: u.String(), Format: format, Include: include}, nil
}

// Scraper reads application endpoints over plain HTTP. It follows no proxy
// and no redirect, bounds the time and the size (headers and body) of a read,
// and is safe for concurrent use.
type Scraper struct {
	client *http.Client
}

// maxResponseHeaderLen bounds the status line and the headers of a response;
// the body has its own bound, structs.AppMetricsMaxBody.
const maxResponseHeaderLen = 16 << 10

// defaultReadTimeout bounds a read when the caller gives no positive timeout.
const defaultReadTimeout = 5 * time.Second

// NewScraper returns a Scraper whose reads each take at most timeout. A
// timeout that is not positive means defaultReadTimeout.
func NewScraper(timeout time.Duration) *Scraper {
	if timeout <= 0 {
		timeout = defaultReadTimeout
	}
	tr := &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: timeout}).DialContext,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: maxResponseHeaderLen,
		MaxIdleConns:           32,
		MaxIdleConnsPerHost:    2,
		IdleConnTimeout:        30 * time.Second,
		DisableCompression:     true,
	}
	return &Scraper{client: &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// Read fetches the target and returns the values it declares. A non-2xx
// status, a redirect, headers over maxResponseHeaderLen bytes, a body over
// structs.AppMetricsMaxBody bytes and a timeout are errors. The body is never logged or returned in an error.
func (s *Scraper) Read(ctx context.Context, t Target) (map[string]Reading, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("build metrics request: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read metrics: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("metrics endpoint answered status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, structs.AppMetricsMaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("read metrics body: %w", err)
	}
	if len(body) > structs.AppMetricsMaxBody {
		return nil, fmt.Errorf("metrics body is larger than %d bytes", structs.AppMetricsMaxBody)
	}

	if t.Format == structs.AppMetricsFormatJSON {
		return ParseJSON(bytes.NewReader(body), t.Include)
	}
	return ParsePrometheus(bytes.NewReader(body), t.Include)
}
