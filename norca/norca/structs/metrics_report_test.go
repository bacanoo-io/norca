// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math"
	"strings"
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
			req: MetricsReportRequest{Target: MetricsTarget{Object: "db.example.com/PostgresCluster/billing"},
				Values: map[string]float64{"replication_lag_seconds": 1}},
		},
		{
			name: "object target with a job",
			req: MetricsReportRequest{Target: MetricsTarget{Job: "orders", Object: "db.example.com/PostgresCluster/billing"},
				Values: values(1)},
			want: "names no job",
		},
		{
			name: "object without a group",
			req: MetricsReportRequest{Target: MetricsTarget{Object: "PostgresCluster/billing"},
				Values: values(1)},
			want: "invalid object kind",
		},
		{
			name: "object with an invalid name",
			req: MetricsReportRequest{Target: MetricsTarget{Object: "db.example.com/PostgresCluster/bad name"},
				Values: values(1)},
			want: "invalid object name",
		},
		{
			name: "object string beyond the longest kind and name",
			req: MetricsReportRequest{Target: MetricsTarget{
				Object: "db.example.com/PostgresCluster/" + strings.Repeat("a", MaxObjectTargetLen)},
				Values: values(1)},
			want: "at most",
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
			req: MetricsReportRequest{Target: MetricsTarget{Job: "orders", Group: "worker", Object: "db.example.com/PostgresCluster/billing"},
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
			// A ttl of 60 in a JSON body is 60 ns, not 60 s.
			name: "ttl in seconds by mistake",
			req:  MetricsReportRequest{Target: groupTarget, Values: values(1), TTL: 60},
			want: "ttl is in nanoseconds; use at least 1s",
		},
		{
			name: "ttl just under a second",
			req:  MetricsReportRequest{Target: groupTarget, Values: values(1), TTL: time.Second - 1},
			want: "ttl is in nanoseconds; use at least 1s",
		},
		{
			name: "ttl of a second",
			req:  MetricsReportRequest{Target: groupTarget, Values: values(1), TTL: time.Second},
		},
		{
			name: "no ttl",
			req:  MetricsReportRequest{Target: groupTarget, Values: values(1)},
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

func TestParseObjectTarget(t *testing.T) {
	ci.Parallel(t)

	kindRef, name, err := ParseObjectTarget("db.example.com/PostgresCluster/billing")
	must.NoError(t, err)
	must.Eq(t, "db.example.com/PostgresCluster", kindRef)
	must.Eq(t, "billing", name)

	for _, bad := range []string{
		"", "billing", "PostgresCluster/billing", "db.example.com/PostgresCluster/",
		"/PostgresCluster/billing", "db.example.com//billing", "a/b/c/d",
	} {
		_, _, err := ParseObjectTarget(bad)
		must.Error(t, err, must.Sprintf("%q", bad))
	}
}

func TestBusReportedSubject(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, "norca.telemetry.eu.reported.srv_1", BusReportedSubject("eu", "srv.1"))
	must.Eq(t, "norca.telemetry.eu_west.reported.srv_1", BusReportedSubject("eu.west", "srv 1"))
}
