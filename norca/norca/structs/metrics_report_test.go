// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestMetricsReportRequest_Validate(t *testing.T) {
	ci.Parallel(t)

	values := func(n int) map[string]float64 {
		m := make(map[string]float64, n)
		for i := 0; i < n; i++ {
			m[fmt.Sprintf("value_%d", i)] = float64(i)
		}
		return m
	}
	groupTarget := MetricsTarget{Job: "orders", Group: "worker"}

	tests := []struct {
		name string
		req  MetricsReportRequest
		want string // empty: valid
	}{
		{
			name: "job and group with two values",
			req: MetricsReportRequest{Target: groupTarget,
				Values: map[string]float64{"queue_depth": 1240, "consumer_lag_seconds": 14.2}},
		},
		{
			name: "object target",
			req: MetricsReportRequest{Target: MetricsTarget{Job: "orders", Object: "worker/Queue/main"},
				Values: map[string]float64{"queue_depth": 1}},
		},
		{
			name: "job without group",
			req:  MetricsReportRequest{Target: MetricsTarget{Job: "orders"}, Values: values(1)},
			want: "group",
		},
		{
			name: "no job",
			req:  MetricsReportRequest{Target: MetricsTarget{Group: "worker"}, Values: values(1)},
			want: "job",
		},
		{
			name: "group and object",
			req: MetricsReportRequest{Target: MetricsTarget{Job: "orders", Group: "worker", Object: "worker/Queue/main"},
				Values: values(1)},
			want: "either a task group or an object",
		},
		{
			name: "no values",
			req:  MetricsReportRequest{Target: groupTarget},
			want: "at least one value",
		},
		{
			name: "sixteen values",
			req:  MetricsReportRequest{Target: groupTarget, Values: values(MaxAppMetricsPerGroup)},
		},
		{
			name: "seventeen values",
			req:  MetricsReportRequest{Target: groupTarget, Values: values(MaxAppMetricsPerGroup + 1)},
			want: "at most 16",
		},
		{
			name: "upper case name",
			req:  MetricsReportRequest{Target: groupTarget, Values: map[string]float64{"Queue": 1}},
			want: "invalid name",
		},
		{
			name: "NaN",
			req:  MetricsReportRequest{Target: groupTarget, Values: map[string]float64{"queue_depth": math.NaN()}},
			want: "not a finite number",
		},
		{
			name: "positive infinity",
			req:  MetricsReportRequest{Target: groupTarget, Values: map[string]float64{"queue_depth": math.Inf(1)}},
			want: "not a finite number",
		},
		{
			name: "negative ttl",
			req:  MetricsReportRequest{Target: groupTarget, Values: values(1), TTL: -time.Second},
			want: "ttl",
		},
		{
			name: "ttl",
			req:  MetricsReportRequest{Target: groupTarget, Values: values(1), TTL: time.Minute},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.req.Validate()
			if tt.want == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tt.want)
		})
	}
}

func TestBusReportedSubject(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, "norca.telemetry.eu.reported.srv_1", BusReportedSubject("eu", "srv.1"))
	must.Eq(t, "norca.telemetry.eu_west.reported.srv_1", BusReportedSubject("eu.west", "srv 1"))
}
