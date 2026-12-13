// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

const reportBody = `{"Namespace":"prod","Target":{"Job":"orders","Group":"worker"},` +
	`"Values":{"queue_depth":1240,"consumer_lag_seconds":14.2}}`

// putReport sends body to the report endpoint and returns the response with
// its body read.
func putReport(t *testing.T, s *TestAgent, method, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, s.HTTPAddr()+"/v1/metrics/report", strings.NewReader(body))
	must.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	must.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	must.NoError(t, err)
	return resp, string(out)
}

func TestHTTP_MetricsReport(t *testing.T) {
	ci.Parallel(t)

	withBus := func(c *Config) { c.Server.Bus = &BusConfig{Enabled: pointer.Of(true)} }
	httpTest(t, withBus, func(s *TestAgent) {
		store := s.Agent.server.State()
		must.NoError(t, store.UpsertNamespaces(90, []*structs.Namespace{{Name: "prod"}}))
		job := mock.Job()
		job.ID, job.Name, job.Namespace = "orders", "orders", "prod"
		job.TaskGroups[0].Name = "worker"
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 100, nil, job))

		// The bus of a new agent is ready a little after its leader. A
		// report that could not be published keeps no slot of its target.
		var first *http.Response
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			resp, body := putReport(t, s, http.MethodPut, reportBody)
			first = resp
			if resp.StatusCode != http.StatusOK {
				return errors.New(resp.Status + ": " + body)
			}
			return nil
		}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)))
		must.Eq(t, http.StatusOK, first.StatusCode)

		// Only PUT and POST report.
		resp, _ := putReport(t, s, http.MethodGet, "")
		must.Eq(t, http.StatusMethodNotAllowed, resp.StatusCode)

		// A second report of the target within a second is refused.
		resp, body := putReport(t, s, http.MethodPost, reportBody)
		must.Eq(t, http.StatusTooManyRequests, resp.StatusCode, must.Sprintf("body: %s", body))
		must.Eq(t, "1", resp.Header.Get("Retry-After"))
	})
}

func TestHTTP_MetricsReport_Refusals(t *testing.T) {
	ci.Parallel(t)

	withBus := func(c *Config) { c.Server.Bus = &BusConfig{Enabled: pointer.Of(true)} }
	httpTest(t, withBus, func(s *TestAgent) {
		tests := []struct {
			name     string
			body     string
			want     int
			wantBody string
		}{
			{"not JSON", `{"Namespace":`, http.StatusBadRequest, ""},
			{"no values", `{"Target":{"Job":"orders","Group":"worker"}}`, http.StatusBadRequest, ""},
			{
				"unknown job",
				`{"Target":{"Job":"missing","Group":"worker"},"Values":{"queue_depth":1}}`,
				http.StatusNotFound,
				"",
			},
			{
				// JSON.stringify(NaN) is null: a measurement that failed
				// is not a zero.
				"null value",
				`{"Target":{"Job":"orders","Group":"worker"},"Values":{"lag":2,"queue_depth":null}}`,
				http.StatusBadRequest,
				`value "queue_depth" is null`,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				resp, body := putReport(t, s, http.MethodPut, tt.body)
				must.Eq(t, tt.want, resp.StatusCode, must.Sprintf("body: %s", body))
				must.StrContains(t, body, tt.wantBody)
			})
		}
	})
}

func TestDecodeMetricsReport(t *testing.T) {
	ci.Parallel(t)

	decode := func(body string) (*api.MetricsReport, error) {
		req := httptest.NewRequest(http.MethodPut, "/v1/metrics/report", strings.NewReader(body))
		return decodeMetricsReport(req)
	}

	got, err := decode(`{"Namespace":"prod","Target":{"Job":"orders","Group":"worker"},` +
		`"Values":{"queue_depth":0,"lag":14.2},"TTL":30000000000}`)
	must.NoError(t, err)
	must.Eq(t, &api.MetricsReport{
		Namespace: "prod",
		Target:    api.MetricsTarget{Job: "orders", Group: "worker"},
		Values:    map[string]float64{"queue_depth": 0, "lag": 14.2},
		TTL:       30 * time.Second,
	}, got)

	tests := []struct {
		name    string
		body    string
		wantErr string
	}{
		{name: "null value", body: `{"Values":{"a":1,"queue_depth":null}}`, wantErr: `value "queue_depth" is null`},
		{name: "null values in lower case", body: `{"values":{"b":null,"a":null}}`, wantErr: `value "a" is null`},
		{name: "text value", body: `{"Values":{"a":"1"}}`, wantErr: "cannot unmarshal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decode(tt.body)
			must.ErrorContains(t, err, tt.wantErr)
		})
	}

	// No values at all is told by the validation of the servers.
	got, err = decode(`{"Target":{"Job":"orders","Group":"worker"},"Values":null}`)
	must.NoError(t, err)
	must.MapEmpty(t, got.Values)
}

func TestHTTP_MetricsReport_BodyLimit(t *testing.T) {
	ci.Parallel(t)

	withBus := func(c *Config) { c.Server.Bus = &BusConfig{Enabled: pointer.Of(true)} }
	httpTest(t, withBus, func(s *TestAgent) {
		// A body over 1 MiB is refused before it is decoded, whatever it holds.
		big := `{"Target":{"Job":"orders","Group":"` + strings.Repeat("a", 2<<20) + `"}}`
		resp, body := putReport(t, s, http.MethodPut, big)
		must.Eq(t, http.StatusRequestEntityTooLarge, resp.StatusCode, must.Sprintf("body: %s", body))

		// An empty body stays a bad request.
		resp, _ = putReport(t, s, http.MethodPut, "")
		must.Eq(t, http.StatusBadRequest, resp.StatusCode)
	})
}

func TestReportSourceAddr(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name       string
		remoteAddr string
		want       string
	}{
		{"ipv4", "192.0.2.7:51234", "192.0.2.7"},
		{"ipv6", "[2001:db8::1]:8080", "2001:db8::1"},
		{"no port", "192.0.2.7", ""},
		{"not an address", "unix-socket", ""},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &http.Request{RemoteAddr: tt.remoteAddr, Header: http.Header{}}
			// A forwarding header is the caller's claim: it is never read.
			req.Header.Set("X-Forwarded-For", "203.0.113.9")
			must.Eq(t, tt.want, reportSourceAddr(req))
		})
	}
}
