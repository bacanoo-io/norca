// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/go-multierror"
)

const (
	// MaxAppMetricsPerGroup is the most names a group's metrics block may
	// include.
	MaxAppMetricsPerGroup = 16

	// MaxAppMetricNameLen is the longest application value name.
	MaxAppMetricNameLen = 64

	// AppMetricsFormatPrometheus and AppMetricsFormatJSON are the formats a
	// task endpoint can answer in.
	AppMetricsFormatPrometheus = "prometheus"
	AppMetricsFormatJSON       = "json"

	// AppMetricsDefaultPath is the path read when the block names none.
	AppMetricsDefaultPath = "/metrics"

	// AppMetricsMaxBody is the most bytes read from one response.
	AppMetricsMaxBody = 64 << 10

	// AppMetricsMinInterval is the shortest read interval a group may ask for.
	AppMetricsMinInterval = time.Second
)

// ValidAppMetricName reports whether name matches ^[a-z0-9_]{1,64}$.
func ValidAppMetricName(name string) bool {
	if len(name) < 1 || len(name) > MaxAppMetricNameLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// TaskGroupMetrics declares the application values the client reads from an
// endpoint of the group's allocations: the address of the port label, the
// host address of the port or, for a bridge or CNI network, the address of
// the allocation.
type TaskGroupMetrics struct {
	// Port is a port label of the group's network.
	Port string

	// Path is the request path; empty means AppMetricsDefaultPath.
	Path string

	// Format is "prometheus" (default) or "json".
	Format string

	// Interval is the read interval; 0 means the client's report interval.
	Interval time.Duration

	// Include names the values that are kept.
	Include []string
}

// Copy returns a deep copy.
func (m *TaskGroupMetrics) Copy() *TaskGroupMetrics {
	if m == nil {
		return nil
	}
	nm := *m
	nm.Include = slices.Clone(m.Include)
	return &nm
}

// Canonicalize sets the defaults.
func (m *TaskGroupMetrics) Canonicalize() {
	if m == nil {
		return
	}
	if m.Path == "" {
		m.Path = AppMetricsDefaultPath
	}
	if m.Format == "" {
		m.Format = AppMetricsFormatPrometheus
	}
	if len(m.Include) == 0 {
		m.Include = nil
	}
}

// Includes reports whether name is one of the included names.
func (m *TaskGroupMetrics) Includes(name string) bool {
	if m == nil {
		return false
	}
	return slices.Contains(m.Include, name)
}

// Validate checks the block against the group it belongs to.
func (m *TaskGroupMetrics) Validate(tg *TaskGroup) error {
	if m == nil {
		return nil
	}
	var mErr multierror.Error
	add := func(format string, args ...any) {
		mErr.Errors = append(mErr.Errors, fmt.Errorf(format, args...))
	}

	if len(m.Include) == 0 {
		add("include must name at least one value")
	}
	if len(m.Include) > MaxAppMetricsPerGroup {
		add("include may hold at most %d names, got %d", MaxAppMetricsPerGroup, len(m.Include))
	}
	seen := make(map[string]struct{}, len(m.Include))
	for _, name := range m.Include {
		if !ValidAppMetricName(name) {
			add("include has an invalid name %q: use 1 to %d characters of a-z, 0-9 and _", name, MaxAppMetricNameLen)
			continue
		}
		if _, dup := seen[name]; dup {
			add("include has a duplicate name %q", name)
		}
		seen[name] = struct{}{}
	}

	if !groupHasPortLabel(tg, m.Port) {
		add("port %q is not a port label of the group", m.Port)
	}
	if m.Format != "" && m.Format != AppMetricsFormatPrometheus && m.Format != AppMetricsFormatJSON {
		add("format must be %q or %q", AppMetricsFormatPrometheus, AppMetricsFormatJSON)
	}
	if m.Path != "" && !strings.HasPrefix(m.Path, "/") {
		add("path must start with /")
	}
	// The client puts the path into the URL as the path alone: a query or a
	// fragment would be escaped into it and never reach the endpoint as such.
	if strings.ContainsAny(m.Path, "?#") {
		add("path must not hold a query")
	}
	if m.Interval != 0 && m.Interval < AppMetricsMinInterval {
		add("interval must be at least %s", AppMetricsMinInterval)
	}
	return mErr.ErrorOrNil()
}

func groupHasPortLabel(tg *TaskGroup, label string) bool {
	if tg == nil || label == "" {
		return false
	}
	for _, n := range tg.Networks {
		for _, p := range n.DynamicPorts {
			if p.Label == label {
				return true
			}
		}
		for _, p := range n.ReservedPorts {
			if p.Label == label {
				return true
			}
		}
	}
	return false
}

// AppUsageValue is one application value over a window: the average of the
// reads, the largest read, and how many reads there were.
type AppUsageValue struct {
	Avg     float64
	Max     float64
	Samples int
}
