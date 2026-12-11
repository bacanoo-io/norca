// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"errors"
	"net"
	"net/http"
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
// those of the body. A report the limits of the servers refuse is answered
// with 429 and a Retry-After header.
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
	var body api.MetricsReport
	if err := decodeBody(req, &body); err != nil {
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
