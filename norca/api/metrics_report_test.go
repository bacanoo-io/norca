// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func TestMetricsReport_JSON(t *testing.T) {
	testutil.Parallel(t)

	var got MetricsReport
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		must.Eq(t, http.MethodPut, r.Method)
		must.Eq(t, "/v1/metrics/report", r.URL.Path)
		must.Eq(t, "prod", r.URL.Query().Get("namespace"))
		must.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()

	c, err := NewClient(&Config{Address: srv.URL})
	must.NoError(t, err)

	report := &MetricsReport{
		Namespace: "prod",
		Target:    MetricsTarget{Job: "orders", Group: "worker"},
		Values:    map[string]float64{"queue_depth": 1240, "consumer_lag_seconds": 14.2},
		TTL:       30 * time.Second,
	}
	_, err = c.Metrics().Report(report, &WriteOptions{Namespace: "prod"})
	must.NoError(t, err)
	must.Eq(t, *report, got)

	// An empty object and TTL are left out of the body.
	raw, err := json.Marshal(&MetricsReport{Target: MetricsTarget{Job: "orders", Group: "worker"}})
	must.NoError(t, err)
	must.Eq(t, `{"Namespace":"","Target":{"Job":"orders","Group":"worker"},"Values":null}`, string(raw))
}

func TestMetrics_Report(t *testing.T) {
	testutil.Parallel(t)

	c, s := makeClient(t, nil, nil)
	defer s.Stop()

	job := testJob()
	_, _, err := c.Jobs().Register(job, nil)
	must.NoError(t, err)

	report := &MetricsReport{
		Target: MetricsTarget{Job: *job.ID, Group: *job.TaskGroups[0].Name},
		Values: map[string]float64{"queue_depth": 1240},
		TTL:    time.Minute,
	}

	// The bus of a new agent is ready a little after its leader; a report that
	// could not be published keeps no slot of its target.
	var wm *WriteMeta
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		var err error
		wm, err = c.Metrics().Report(report, nil)
		return err
	}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)))
	must.NotNil(t, wm)

	// A second report of the target within a second is refused.
	_, err = c.Metrics().Report(report, nil)
	must.Error(t, err)
	var respErr UnexpectedResponseError
	must.True(t, errors.As(err, &respErr), must.Sprintf("got: %v", err))
	must.Eq(t, http.StatusTooManyRequests, respErr.StatusCode())

	// A job the namespace does not have is a 404.
	_, err = c.Metrics().Report(&MetricsReport{
		Target: MetricsTarget{Job: "missing", Group: "group1"},
		Values: map[string]float64{"queue_depth": 1},
	}, nil)
	must.True(t, errors.As(err, &respErr), must.Sprintf("got: %v", err))
	must.Eq(t, http.StatusNotFound, respErr.StatusCode())
}
