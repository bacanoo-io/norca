// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// The servers answer with the status 429 when one of them is not healthy.
func TestOperator_AutopilotServerHealth_Unhealthy(t *testing.T) {
	body := `{"Healthy": false, "Servers": [{"Name": "server-2", "LastContact": "3s"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	client, err := NewClient(&Config{Address: srv.URL})
	must.NoError(t, err)

	health, _, err := client.Operator().AutopilotServerHealth(nil)
	must.NoError(t, err)
	must.False(t, health.Healthy)
	must.Len(t, 1, health.Servers)
	must.Eq(t, 3*time.Second, health.Servers[0].LastContact)

	body = "too many requests"
	_, _, err = client.Operator().AutopilotServerHealth(nil)
	must.ErrorContains(t, err, "too many requests")
}

func TestServerHealth_JSON(t *testing.T) {
	health := ServerHealth{Name: "server-2", LastContact: 20 * time.Millisecond, ClockAhead: -1500 * time.Millisecond, ClockDiffers: true}
	buf, err := json.Marshal(&health)
	must.NoError(t, err)

	var fields map[string]any
	must.NoError(t, json.Unmarshal(buf, &fields))
	must.Eq[any](t, "20ms", fields["LastContact"])
	must.Eq[any](t, "-1.5s", fields["ClockAhead"])
	must.Eq[any](t, true, fields["ClockDiffers"])

	var got ServerHealth
	must.NoError(t, json.Unmarshal(buf, &got))
	must.Eq(t, health, got)

	must.Error(t, json.Unmarshal([]byte(`{"ClockAhead": "much"}`), &got))
}
