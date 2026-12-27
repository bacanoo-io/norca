// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package prometheus

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// testPlugin returns a plugin that asks the server of a handler, whose
// configuration has the values of extra as well.
func testPlugin(t *testing.T, handler http.HandlerFunc, extra map[string]string) plugins.APM {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cfg := map[string]string{configKeyAddress: srv.URL}
	for k, v := range extra {
		cfg[k] = v
	}
	p := NewPrometheusPlugin(hclog.NewNullLogger())
	must.NoError(t, p.SetConfig(cfg))
	return p
}

func lastMinute() sdk.TimeRange {
	now := time.Now()
	return sdk.TimeRange{From: now.Add(-time.Minute), To: now}
}

// An answer is read up to its largest size and refused there: the server that
// sends it is not read to the end.
func TestAPMPlugin_AnswerSize(t *testing.T) {
	const chunk = 64 << 10
	sent := make(chan int, 1)
	p := testPlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		n := 0
		defer func() { sent <- n }()
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[`)
		points := strings.Repeat(`[1700000000,"1"],`, chunk/17)
		for n < 256<<20 {
			m, err := io.WriteString(w, points)
			n += m
			if err != nil {
				return
			}
		}
	}, nil)
	_, err := p.Query("up", lastMinute())
	must.ErrorContains(t, err, "the answer is larger than 2 MiB")
	must.Less(t, 64<<20, <-sent) // what the buffers of the connection hold
}

// The longest series that Prometheus gives fits into the largest answer.
func TestAPMPlugin_LongestSeries(t *testing.T) {
	p := testPlugin(t, func(w http.ResponseWriter, _ *http.Request) {
		points := strings.Repeat(`[1700000000.123,"-1.7976931348623157e+308"],`, maxQueryPoints)
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[`+
			strings.TrimSuffix(points, ",")+`]}]}}`)
	}, nil)
	ms, err := p.Query("up", lastMinute())
	must.NoError(t, err)
	must.Len(t, maxQueryPoints, ms)
}

// A query of a check asks for two series: the second one is enough to refuse it.
func TestAPMPlugin_AsksForTwoSeries(t *testing.T) {
	limits := make(chan string, 2)
	p := testPlugin(t, func(w http.ResponseWriter, r *http.Request) {
		limits <- r.FormValue("limit")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}, nil)
	r := lastMinute()
	_, err := p.Query("up", r)
	must.NoError(t, err)
	r.From = r.To
	_, err = p.Query("up", r)
	must.NoError(t, err)
	must.Eq(t, "2", <-limits)
	must.Eq(t, "2", <-limits)
}

// JSON has null for every object. In an answer it is an error of the query.
func TestAPMPlugin_NullInAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, data, err string
		isInstant       bool
	}{
		{"a series", `{"resultType":"matrix","result":[null]}`, "empty entry", false},
		{"a sample", `{"resultType":"vector","result":[null]}`, "empty entry", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testPlugin(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"status":"success","data":`+tc.data+`}`)
			}, nil)
			r := lastMinute()
			if tc.isInstant {
				r.From = r.To
			}
			_, err := p.Query("up", r)
			must.ErrorContains(t, err, tc.err)
		})
	}
}
