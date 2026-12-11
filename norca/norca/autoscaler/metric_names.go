// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	multierror "github.com/hashicorp/go-multierror"
)

// metricKind is the family of values a check metric name reads.
type metricKind int

const (
	// metricResource is one of the four resource values of a task group
	// (CPU and memory, as a percentage or as an amount).
	metricResource metricKind = iota

	// metricApp is a value the application reports, read by its name.
	metricApp

	// metricState is a count the server samples (the allocations of the
	// group), read as the mean over the window.
	metricState

	// metricCounter is a count that adds up over the window (the OOM kills).
	metricCounter

	// metricReported is a value an operator reported for the task group, valid
	// for the time to live of its report.
	metricReported
)

// Prefixes of the check metric names.
const (
	// groupMetricPrefix starts the names that read the values of the policy's
	// own task group or, with the /<group>/<job>@<namespace> suffix, of
	// another one.
	groupMetricPrefix = "group."

	appMetricPrefix      = "app."
	groupAppMetricPrefix = groupMetricPrefix + "app."

	reportedMetricPrefix      = "reported."
	groupReportedMetricPrefix = groupMetricPrefix + "reported."
)

// namedMetricPrefixes are the prefixes of the names that carry the name of a
// value after them.
var namedMetricPrefixes = []struct {
	prefix string
	kind   metricKind
}{
	{appMetricPrefix, metricApp},
	{groupAppMetricPrefix, metricApp},
	{reportedMetricPrefix, metricReported},
	{groupReportedMetricPrefix, metricReported},
}

// metricRef is a check metric name, parsed.
type metricRef struct {
	kind metricKind

	// usage is the resource value of a metricResource.
	usage usageMetric

	// name is the name of the application value of a metricApp, or the name
	// in the metrics store of a metricState or metricCounter.
	name string
}

// groupResourceMetrics maps the group.* names to the resource values. The
// first four give the same values as the norca.* names; the throttling and
// the page cache have no norca.* name.
var groupResourceMetrics = map[string]usageMetric{
	groupMetricPrefix + "cpu":             usageCPUPercent,
	groupMetricPrefix + "memory":          usageMemoryPercent,
	groupMetricPrefix + "cpu_mhz":         usageCPUMHz,
	groupMetricPrefix + "memory_mb":       usageMemoryMB,
	groupMetricPrefix + "cpu_throttled":   usageCPUThrottled,
	groupMetricPrefix + "memory_cache_mb": usageMemoryCacheMB,
}

// groupCountMetrics maps the group.* names of the counts to their kind and
// their name in the metrics store.
var groupCountMetrics = map[string]metricRef{
	groupMetricPrefix + "oom_kills":      {kind: metricCounter, name: metricsstore.MetricOOMKills},
	groupMetricPrefix + "allocs_running": {kind: metricState, name: metricsstore.MetricAllocsRunning},
	groupMetricPrefix + "allocs_queued":  {kind: metricState, name: metricsstore.MetricAllocsQueued},
}

// parseMetricName parses a check metric without the target suffix:
//
//	norca.cpu | norca.memory | norca.cpu_mhz | norca.memory_mb
//	group.cpu | group.memory | group.cpu_mhz | group.memory_mb
//	group.cpu_throttled | group.memory_cache_mb
//	group.oom_kills | group.allocs_running | group.allocs_queued
//	app.<name> | group.app.<name>
//	reported.<name> | group.reported.<name>
//
// The norca.* names are the built-in metrics and keep their meaning.
func parseMetricName(expr string) (metricRef, bool) {
	if m, ok := builtinMetrics[expr]; ok {
		return metricRef{kind: metricResource, usage: m}, true
	}
	if m, ok := groupResourceMetrics[expr]; ok {
		return metricRef{kind: metricResource, usage: m}, true
	}
	if ref, ok := groupCountMetrics[expr]; ok {
		return ref, true
	}
	for _, p := range namedMetricPrefixes {
		if name, ok := strings.CutPrefix(expr, p.prefix); ok {
			if !structs.ValidAppMetricName(name) {
				return metricRef{}, false
			}
			return metricRef{kind: p.kind, name: name}, true
		}
	}
	return metricRef{}, false
}

// IsCheckMetric reports whether name is a metric a check can read by name: a
// built-in metric, a group.* resource name or an application value, each with
// or without the /<group>/<job>@<namespace> suffix. IsBuiltinMetric keeps its
// meaning: only the norca.* names.
func IsCheckMetric(name string) bool {
	expr, _, _, err := SplitGroupSuffix(name)
	if err != nil {
		return false
	}
	_, ok := parseMetricName(expr)
	return ok
}

// CheckMetricForms returns the forms of a check metric name, for messages.
func CheckMetricForms() []string {
	forms := BuiltinMetrics()
	forms = append(forms,
		groupMetricPrefix+"cpu", groupMetricPrefix+"memory",
		groupMetricPrefix+"cpu_mhz", groupMetricPrefix+"memory_mb",
		groupMetricPrefix+"cpu_throttled", groupMetricPrefix+"memory_cache_mb",
		groupMetricPrefix+"oom_kills", groupMetricPrefix+"allocs_running",
		groupMetricPrefix+"allocs_queued",
		appMetricPrefix+"<name>", groupAppMetricPrefix+"<name>",
		reportedMetricPrefix+"<name>", groupReportedMetricPrefix+"<name>")
	return forms
}

// ValidateAppMetricNames reports the checks of the task group's policy that
// read an application value of the group itself that its metrics block does
// not include: nothing would ever report that value. A name read through the
// /<group>/<job>@<namespace> suffix belongs to another group's block and is
// not checked here.
func ValidateAppMetricNames(tg *structs.TaskGroup) error {
	if tg == nil || tg.Scaling == nil || BoundsOnly(tg.Scaling) {
		return nil
	}
	tp, err := TypedPolicy(tg.Scaling)
	if err != nil || tp == nil {
		// The policy document is reported by the policy validation.
		return nil
	}

	var mErr *multierror.Error
	for _, c := range tp.Checks {
		if c == nil || c.Metric == "" {
			continue
		}
		expr, _, suffixed, err := SplitGroupSuffix(c.Metric)
		if err != nil || suffixed {
			continue
		}
		ref, ok := parseMetricName(expr)
		if !ok || ref.kind != metricApp {
			continue
		}
		if !tg.Metrics.Includes(ref.name) {
			mErr = multierror.Append(mErr, fmt.Errorf(
				"check %q: the metrics block of group %q does not include %q", c.Name, tg.Name, ref.name))
		}
	}
	return mErr.ErrorOrNil()
}
