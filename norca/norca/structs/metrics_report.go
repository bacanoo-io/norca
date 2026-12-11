// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math"
	"slices"
	"strings"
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
// or a custom object.
type MetricsTarget struct {
	Job   string
	Group string

	// Object is "<group>/<Kind>/<name>", the API group and kind of the
	// object and its name; it is empty for a task group, and a target with
	// an object names no job.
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
	case r.Target.Group != "" && r.Target.Object != "":
		add("target names either a task group or an object, not both")
	case r.Target.Object != "":
		if r.Target.Job != "" {
			add("an object target names no job")
		}
		if err := validateObjectTarget(r.Target.Object); err != nil {
			add("%v", err)
		}
	case r.Target.Job == "":
		add("target needs a job")
	case r.Target.Group == "":
		add("target needs a group, or an object")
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

	switch {
	case r.TTL < 0:
		add("ttl must not be negative")
	case r.TTL > 0 && r.TTL < time.Second:
		// A ttl under a second is a number of seconds sent as nanoseconds,
		// which would expire the values at once.
		add("ttl is in nanoseconds; use at least 1s")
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

const (
	// maxObjectKindLength is the longest kind name; validObjectKindName
	// allows a letter and 62 more characters.
	maxObjectKindLength = 63

	// maxObjectNameLength is the longest object name; validCustomObjectName
	// allows 128 characters.
	maxObjectNameLength = 128

	// MaxObjectTargetLen is the longest object target: a group
	// (maxObjectGroupLength), a kind, a name and the two slashes between them.
	MaxObjectTargetLen = maxObjectGroupLength + 1 + maxObjectKindLength + 1 + maxObjectNameLength
)

// ParseObjectTarget splits an object target "<group>/<Kind>/<name>" into the
// kind reference "<group>/<Kind>" and the object name. It checks the shape,
// not the characters of the parts.
func ParseObjectTarget(s string) (kindRef, name string, err error) {
	i := strings.LastIndex(s, "/")
	if i < 0 {
		return "", "", fmt.Errorf("invalid object %q, must be <group>/<Kind>/<name>", s)
	}
	kindRef, name = s[:i], s[i+1:]
	if _, _, err := ParseObjectKindRef(kindRef); err != nil {
		return "", "", fmt.Errorf("invalid object %q: %w", s, err)
	}
	if name == "" {
		return "", "", fmt.Errorf("invalid object %q, the name is empty", s)
	}
	return kindRef, name, nil
}

// validateObjectTarget checks an object target of a report: its length, its
// shape and the characters of the kind and the name, so that a string that no
// object can have never reaches a state lookup.
func validateObjectTarget(s string) error {
	if len(s) > MaxObjectTargetLen {
		return fmt.Errorf("object may be at most %d characters, got %d", MaxObjectTargetLen, len(s))
	}
	kindRef, name, err := ParseObjectTarget(s)
	if err != nil {
		return err
	}
	group, kind, _ := ParseObjectKindRef(kindRef)
	if err := ValidateObjectKindName(group, kind); err != nil {
		return fmt.Errorf("invalid object kind %q: %w", kindRef, err)
	}
	if !validCustomObjectName.MatchString(name) {
		return fmt.Errorf("invalid object name %q, must match regex %s", name, validCustomObjectName)
	}
	return nil
}
