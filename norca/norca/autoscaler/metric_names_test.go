// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestParseMetricName(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		in   string
		ok   bool
		kind metricKind
		use  usageMetric
		name string
	}{
		{in: "norca.cpu", ok: true, kind: metricResource, use: usageCPUPercent},
		{in: "norca.memory", ok: true, kind: metricResource, use: usageMemoryPercent},
		{in: "norca.cpu_mhz", ok: true, kind: metricResource, use: usageCPUMHz},
		{in: "norca.memory_mb", ok: true, kind: metricResource, use: usageMemoryMB},
		{in: "group.cpu", ok: true, kind: metricResource, use: usageCPUPercent},
		{in: "group.memory", ok: true, kind: metricResource, use: usageMemoryPercent},
		{in: "group.cpu_mhz", ok: true, kind: metricResource, use: usageCPUMHz},
		{in: "group.memory_mb", ok: true, kind: metricResource, use: usageMemoryMB},
		{in: "app.inflight", ok: true, kind: metricApp, name: "inflight"},
		{in: "group.app.avg_latency", ok: true, kind: metricApp, name: "avg_latency"},
		{in: "reported.queue_depth", ok: true, kind: metricReported, name: "queue_depth"},
		{in: "group.reported.queue_depth", ok: true, kind: metricReported, name: "queue_depth"},
		{in: "reported.Bad"},
		{in: "reported."},
		{in: "group.reported."},
		{in: "app.Bad"},
		{in: "app."},
		{in: "group.app."},
		{in: "app." + strings.Repeat("a", 65)},
		{in: "app." + strings.Repeat("a", 64), ok: true, kind: metricApp, name: strings.Repeat("a", 64)},
		{in: "nomad.gpu"},
		{in: "group.disk"},
		{in: ""},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			ref, ok := parseMetricName(tt.in)
			must.Eq(t, tt.ok, ok)
			if !ok {
				return
			}
			must.Eq(t, tt.kind, ref.kind)
			must.Eq(t, tt.use, ref.usage)
			must.Eq(t, tt.name, ref.name)
		})
	}
}

func TestIsCheckMetric(t *testing.T) {
	ci.Parallel(t)

	for _, name := range []string{
		"norca.cpu", "group.memory_mb", "app.inflight", "group.app.inflight",
		"app.inflight/g2/j@default", "norca.cpu/g2/j@default",
		"reported.queue_depth", "group.reported.queue_depth", "reported.queue_depth/g2/j@default",
	} {
		must.True(t, IsCheckMetric(name), must.Sprint(name))
	}
	for _, name := range []string{"nomad.gpu", "app.", "app.Bad/g/j@default", "app.inflight/g", "reported.", ""} {
		must.False(t, IsCheckMetric(name), must.Sprint(name))
	}

	// The built-in names keep their meaning.
	must.True(t, IsBuiltinMetric("norca.cpu"))
	must.False(t, IsBuiltinMetric("group.cpu"))
	must.False(t, IsBuiltinMetric("app.inflight"))
}

// groupWithMetrics returns a task group with a scaling policy whose only
// check reads metric, and a metrics block that includes the names.
func groupWithMetrics(metric string, include ...string) *structs.TaskGroup {
	tg := &structs.TaskGroup{
		Name: "g",
		Scaling: &structs.ScalingPolicy{
			Enabled: true,
			Min:     1,
			Max:     10,
			Checks: []*structs.ScalingCheck{{
				Name:           "c",
				Metric:         metric,
				Strategy:       "target-value",
				StrategyConfig: map[string]string{"target": "50"},
			}},
		},
	}
	if include != nil {
		tg.Metrics = &structs.TaskGroupMetrics{Include: include}
	}
	return tg
}

func TestValidateAppMetricNames(t *testing.T) {
	ci.Parallel(t)

	must.ErrorContains(t, ValidateAppMetricNames(groupWithMetrics("app.queue", "inflight")),
		`check "c": the metrics block of group "g" does not include "queue"`)
	must.ErrorContains(t, ValidateAppMetricNames(groupWithMetrics("group.app.queue", "inflight")),
		`does not include "queue"`)

	// A group without a metrics block declares nothing.
	must.ErrorContains(t, ValidateAppMetricNames(groupWithMetrics("app.inflight")),
		`does not include "inflight"`)

	// A declared name, a resource and another group's value are accepted.
	must.NoError(t, ValidateAppMetricNames(groupWithMetrics("app.inflight", "inflight")))
	must.NoError(t, ValidateAppMetricNames(groupWithMetrics("group.cpu", "inflight")))
	must.NoError(t, ValidateAppMetricNames(groupWithMetrics("group.app.queue/other/j@default", "inflight")))

	// An operator reports a reported value; the metrics block does not list it.
	must.NoError(t, ValidateAppMetricNames(groupWithMetrics("reported.queue_depth", "inflight")))
	must.NoError(t, ValidateAppMetricNames(groupWithMetrics("group.reported.queue_depth")))

	// No policy, or a policy without checks, has nothing to check.
	must.NoError(t, ValidateAppMetricNames(&structs.TaskGroup{Name: "g"}))
}
