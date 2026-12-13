// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// metricsReportMaxBody is the largest body of a report; a report of the most
// values a group may have is a few kilobytes.
const metricsReportMaxBody = 1 << 20

// MetricsReportRequest handles PUT|POST /v1/metrics/report, which reports
// values an operator measured for a task group or a custom object. The body
// is an api.MetricsReport; the namespace and the region of the query override
// those of the body. A report with a null value is answered with 400. A report
// the limits of the servers refuse is answered with 429 and a Retry-After
// header.
//
// With ACLs off, each caller of a server agent has a budget of reports of its
// own, told apart by the address of its connection. Behind a proxy, and on a
// client agent (which forwards to a server over one connection), all callers
// share the address of the proxy or the agent and so one budget.
func (s *HTTPServer) MetricsReportRequest(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	if req.Method != http.MethodPut && req.Method != http.MethodPost {
		return nil, CodedError(http.StatusMethodNotAllowed, ErrInvalidMethod)
	}

	if req.Body != http.NoBody {
		req.Body = http.MaxBytesReader(resp, req.Body, metricsReportMaxBody)
	}
	body, err := decodeMetricsReport(req)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, CodedError(http.StatusRequestEntityTooLarge, "the report is larger than 1MiB")
		}
		return nil, CodedError(http.StatusBadRequest, err.Error())
	}

	args := structs.MetricsReportRequest{
		Target: structs.MetricsTarget{
			Job:    body.Target.Job,
			Group:  body.Target.Group,
			Object: body.Target.Object,
		},
		Values:     body.Values,
		TTL:        body.TTL,
		SourceAddr: reportSourceAddr(req),
	}
	args.Namespace = body.Namespace
	// parseWriteRequest overrides Namespace, Region and AuthToken based on
	// the values of the HTTP request.
	s.parseWriteRequest(req, &args.WriteRequest)

	var out structs.MetricsReportResponse
	if err := s.agent.RPC(structs.MetricsReportRPCMethod, &args, &out); err != nil {
		if code, _, ok := structs.CodeFromRPCCodedErr(err); ok && code == http.StatusTooManyRequests {
			resp.Header().Set("Retry-After", strconv.Itoa(structs.MetricsReportRetryAfterSeconds))
		}
		return nil, err
	}
	setIndex(resp, out.Index)
	return &out, nil
}

// decodeMetricsReport reads the body of a report. A value that is null is an
// error that names it: null is what a reporter's JSON encoder writes for a
// measurement that failed (NaN), and decoded as a number it would be a zero,
// a measured "nothing to do".
func decodeMetricsReport(req *http.Request) (*api.MetricsReport, error) {
	var body struct {
		api.MetricsReport
		// Values takes the place of the values of the report while the
		// body is decoded: a pointer tells a null from a number.
		Values map[string]*float64
	}
	if err := decodeBody(req, &body); err != nil {
		return nil, err
	}

	report := body.MetricsReport
	report.Values = make(map[string]float64, len(body.Values))
	for _, name := range slices.Sorted(maps.Keys(body.Values)) {
		v := body.Values[name]
		if v == nil {
			return nil, fmt.Errorf("value %q is null, not a number", name)
		}
		report.Values[name] = *v
	}
	return &report, nil
}

// reportSourceAddr returns the IP of the connection req arrived on, or "" if
// it has none. Headers such as X-Forwarded-For are the caller's own claim and
// are never read.
func reportSourceAddr(req *http.Request) string {
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil || net.ParseIP(host) == nil {
		return ""
	}
	return host
}
