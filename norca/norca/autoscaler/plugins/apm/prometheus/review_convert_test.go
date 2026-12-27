// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package prometheus

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// The step of a range query: whole seconds, at most 11000 points with both
// ends of the range.
func TestReviewPrometheus_Step(t *testing.T) {
	for _, tt := range []struct {
		window time.Duration
		want   time.Duration
	}{
		{time.Second, time.Second},
		{time.Minute, time.Second},
		// 10999 steps of 1 s are 11000 points, one second more is one too many.
		{10999 * time.Second, time.Second},
		{11000 * time.Second, 2 * time.Second},
		// 86400 / 10999 = 7.86.
		{24 * time.Hour, 8 * time.Second},
	} {
		at := time.Unix(1_700_000_000, 0)
		must.Eq(t, tt.want, queryStep(sdk.TimeRange{From: at.Add(-tt.window), To: at}), must.Sprint(tt.window))
	}
}

// Answers of the query API and the points a check gets of them.
func TestReviewPrometheus_Conversion(t *testing.T) {
	const ts = 1_700_000_000
	series := func(points string) string {
		return `{"metric":{},"values":[` + points + `]}`
	}
	matrix := func(s string) string { return `{"resultType":"matrix","result":[` + s + `]}` }
	for _, tt := range []struct {
		name    string
		data    string
		instant bool
		want    []float64
		err     string
	}{
		{"a series", matrix(series(`[1700000000,"1.5"],[1700000001,"2"]`)), false, []float64{1.5, 2}, ""},
		{"a zero is a value", matrix(series(`[1700000000,"0"]`)), false, []float64{0}, ""},
		// No series is no point: the check has no data, and not 0.
		{"no series", matrix(""), false, nil, ""},
		{"no vector", `{"resultType":"vector","result":[]}`, true, nil, ""},
		{"two series", matrix(series(`[1700000000,"1"]`) + "," + series(`[1700000000,"2"]`)), false, nil, "only 1 is expected"},
		{"two vectors", `{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"1"]},{"metric":{},"value":[1700000000,"2"]}]}`, true, nil, "only 1 is expected"},
		{"a scalar", `{"resultType":"scalar","result":[1700000000,"3"]}`, true, []float64{3}, ""},
		// One second without traffic (0 / 0) does not fail the whole window. What
		// is not a finite number is left out or refused later, with the values of
		// every source.
		{"one point is NaN", matrix(series(`[1700000000,"NaN"],[1700000001,"2"]`)), false, []float64{math.NaN(), 2}, ""},
		{"infinite", matrix(series(`[1700000000,"+Inf"]`)), false, []float64{math.Inf(1)}, ""},
		{"a string", `{"resultType":"string","result":[1700000000,"x"]}`, true, nil, "unexpected value type"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				want := "/api/v1/query_range"
				if tt.instant {
					want = "/api/v1/query"
				}
				if r.URL.Path != want {
					http.Error(w, r.URL.Path, http.StatusNotFound)
					return
				}
				_, _ = fmt.Fprintf(w, `{"status":"success","data":%s}`, tt.data)
			}))
			defer srv.Close()
			apm := NewPrometheusPlugin(hclog.NewNullLogger())
			must.NoError(t, apm.SetConfig(map[string]string{"address": srv.URL}))
			r := sdk.TimeRange{From: time.Unix(ts-60, 0), To: time.Unix(ts, 0)}
			if tt.instant {
				r.From = r.To
			}
			ms, err := apm.Query("q", r)
			if tt.err != "" {
				must.ErrorContains(t, err, tt.err)
				return
			}
			must.NoError(t, err)
			must.Len(t, len(tt.want), ms)
			for i, want := range tt.want {
				must.True(t, want == ms[i].Value || math.IsNaN(want) && math.IsNaN(ms[i].Value), must.Sprint(ms[i].Value))
				must.Eq(t, int64(ts+i), ms[i].Timestamp.Unix())
			}
		})
	}
}
