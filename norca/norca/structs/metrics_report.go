// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/hashicorp/go-multierror"
)

const (
	// MetricsReportRPCMethod is the endpoint an operator reports values on.
	//
	// Args: MetricsReportRequest
	// Reply: MetricsReportResponse
	MetricsReportRPCMethod = "Metrics.Report"

	// MetricsReportMinInterval is the shortest time between two reports of
	// one target; a report that comes sooner is refused.
	MetricsReportMinInterval = time.Second

	// MetricsReportRetryAfterSeconds is the wait a refused report is told to
	// keep before it tries again.
	MetricsReportRetryAfterSeconds = 1
)

// MetricsTarget names what reported values belong to: a task group of a job,
// or an object of a job.
type MetricsTarget struct {
	Job   string
	Group string

	// Object is "<group>/<Kind>/<name>"; it is empty for a task group.
	Object string
}

// MetricsReportRequest reports values an operator measured for a target.
type MetricsReportRequest struct {
	Target MetricsTarget

	// Values maps a value name to its value.
	Values map[string]float64

	// TTL is how long the values stay current; 0 takes the default of the
	// reading policy.
	TTL time.Duration

	// SourceAddr is the address of the HTTP caller, set by the HTTP layer of
	// a server agent for a request that reaches the endpoint without a
	// connection. The endpoint reads it only then, to give the callers of one
	// server a budget each when ACLs are off; a request that arrives on a
	// connection is keyed by the address of the connection.
	SourceAddr string

	WriteRequest // Namespace, Region, AuthToken
}

// MetricsReportResponse is the answer to a report.
type MetricsReportResponse struct {
	WriteMeta
}

// Validate checks the shape of the request; the target and the ACL are
// checked by the endpoint.
func (r *MetricsReportRequest) Validate() error {
	var mErr multierror.Error
	add := func(format string, args ...any) {
		mErr.Errors = append(mErr.Errors, fmt.Errorf(format, args...))
	}

	switch {
	case r.Target.Job == "":
		add("target needs a job")
	case r.Target.Group != "" && r.Target.Object != "":
		add("target names either a task group or an object, not both")
	case r.Target.Group == "" && r.Target.Object == "":
		add("target needs a group, or an object of the job")
	}

	if len(r.Values) == 0 {
		add("report needs at least one value")
	}
	if len(r.Values) > MaxAppMetricsPerGroup {
		add("report may hold at most %d values, got %d", MaxAppMetricsPerGroup, len(r.Values))
	}
	names := make([]string, 0, len(r.Values))
	for name := range r.Values {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if !ValidAppMetricName(name) {
			add("invalid name %q: use 1 to %d characters of a-z, 0-9 and _", name, MaxAppMetricNameLen)
			continue
		}
		if v := r.Values[name]; math.IsNaN(v) || math.IsInf(v, 0) {
			add("value %q is not a finite number", name)
		}
	}

	if r.TTL < 0 {
		add("ttl must not be negative")
	}
	return mErr.ErrorOrNil()
}

// ReportedMetrics is the message of reported values on the system bus: the
// server that took a report publishes it for every server of the region.
type ReportedMetrics struct {
	Namespace string
	Target    MetricsTarget
	Values    map[string]float64
	TTL       time.Duration

	// At is when the server took the report; Server is its ID.
	At     time.Time
	Server string
}
