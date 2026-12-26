// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestParseMetricsTime(t *testing.T) {
	ci.Parallel(t)

	zero, err := parseMetricsTime("")
	must.NoError(t, err)
	must.True(t, zero.IsZero())

	ts, err := parseMetricsTime("2026-10-31T10:00:00Z")
	must.NoError(t, err)
	must.Eq(t, time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC), ts)

	ts, err = parseMetricsTime("1761904800")
	must.NoError(t, err)
	must.Eq(t, int64(1761904800), ts.Unix())

	ts, err = parseMetricsTime("1h")
	must.NoError(t, err)
	must.Less(t, 5*time.Second, time.Since(ts)-time.Hour)

	_, err = parseMetricsTime("yesterday")
	must.ErrorContains(t, err, "not an RFC 3339 time")
}

// TestHTTP_MetricsStore checks the routes against a server without the
// store (the default of test agents).
func TestHTTP_MetricsStore(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		req, err := http.NewRequest(http.MethodGet, "/v1/metrics/history?job=api&group=web&from=1h&max_points=10", nil)
		must.NoError(t, err)
		obj, err := s.Server.MetricsHistoryRequest(httptest.NewRecorder(), req)
		must.NoError(t, err)
		history := obj.(structs.MetricsHistoryResponse)
		must.False(t, history.Enabled)

		req, err = http.NewRequest(http.MethodGet, "/v1/metrics/history?job=api&group=web&max_points=-1", nil)
		must.NoError(t, err)
		_, err = s.Server.MetricsHistoryRequest(httptest.NewRecorder(), req)
		must.ErrorContains(t, err, "invalid max_points")

		req, err = http.NewRequest(http.MethodGet, "/v1/operator/metrics-store", nil)
		must.NoError(t, err)
		obj, err = s.Server.OperatorMetricsStoreStatus(httptest.NewRecorder(), req)
		must.NoError(t, err)
		must.False(t, obj.(*structs.MetricsStoreStatus).Enabled)
	})
}

// TestHTTP_MetricsStore_Unavailable checks the routes of a server whose
// metrics store cannot be opened: 503 for the values, and the reason in the
// status.
func TestHTTP_MetricsStore_Unavailable(t *testing.T) {
	ci.Parallel(t)
	// A file is where the directory of the store should be.
	file := filepath.Join(t.TempDir(), "tsdb")
	must.NoError(t, os.WriteFile(file, nil, 0o600))
	httpTest(t, func(c *Config) {
		c.Server.DataDir = filepath.Dir(file)
		c.Server.Bus = &BusConfig{Enabled: pointer.Of(true)}
		c.Server.MetricsStore = &MetricsStoreConfig{Enabled: pointer.Of(true)}
	}, func(s *TestAgent) {
		for _, path := range []string{"history?job=api&group=web", "series", "summary?job=api&group=web"} {
			resp, err := http.Get(s.HTTPAddr() + "/v1/metrics/" + path)
			must.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			must.NoError(t, err)
			must.NoError(t, resp.Body.Close())
			must.Eq(t, http.StatusServiceUnavailable, resp.StatusCode, must.Sprint(path))
			must.StrContains(t, string(body), "is not available")
		}

		status, _, err := s.Client().Operator().MetricsStoreStatus("", nil)
		must.NoError(t, err)
		must.False(t, status.Enabled)
		must.StrContains(t, status.Error, file)
	})
}
