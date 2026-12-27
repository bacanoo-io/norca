// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func TestOperatorAutopilotHealthCommand(t *testing.T) {
	ci.Parallel(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/operator/autopilot/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"Healthy": false, "FailureTolerance": 1, "Servers": [
			{"Name": "server-2.global", "ID": "id-2", "SerfStatus": "alive", "Healthy": true, "Voter": true,
			 "LastContact": "35ms", "LastIndex": 120, "ClockAhead": "-2.5s", "ClockDiffers": true},
			{"Name": "server-1.global", "ID": "id-1", "SerfStatus": "alive", "Healthy": true, "Voter": true,
			 "Leader": true, "LastContact": "0s", "LastIndex": 121, "ClockAhead": "100us"},
			{"Name": "server-3.global", "ID": "id-3", "SerfStatus": "failed", "LastContact": "9s",
			 "LastIndex": 88, "ClockAhead": "0s"}]}`))
	}))
	defer srv.Close()

	run := func(args ...string) (int, string, string) {
		ui := cli.NewMockUi()
		cmd := &OperatorAutopilotHealthCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run(append([]string{"-address=" + srv.URL}, args...))
		return code, ui.OutputWriter.String(), ui.ErrorWriter.String()
	}

	code, out, stderr := run()
	must.Zero(t, code, must.Sprint(stderr))
	must.Eq(t, `Healthy           = false
Failure Tolerance = 1

Name             Status  Healthy  Leader  Voter  Last Contact  Last Index  Clock
server-1.global  alive   true     true    true   0s            121         ok
server-2.global  alive   true     false   true   35ms          120         2.5s behind
server-3.global  failed  false    false   false  9s            88          unknown
`, out)
	must.StrContains(t, stderr, "The clocks of 1 server(s) differ from that of the leader by more than one second.")

	code, out, _ = run("-json")
	must.Zero(t, code)
	var health struct{ Servers []map[string]any }
	must.NoError(t, json.Unmarshal([]byte(out), &health))
	must.Eq[any](t, "-2.5s", health.Servers[0]["ClockAhead"])
	must.Eq[any](t, true, health.Servers[0]["ClockDiffers"])

	code, out, _ = run("-t", "{{range .Servers}}{{.ClockDiffers}} {{end}}")
	must.Zero(t, code)
	must.Eq(t, "true false false \n", out)

	code, _, stderr = run("server-1")
	must.One(t, code)
	must.StrContains(t, stderr, "This command takes no arguments")
}
