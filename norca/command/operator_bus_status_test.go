// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"regexp"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

func TestOperatorBusStatusCommand(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &OperatorBusStatusCommand{}

	s, client, addr := testServer(t, false, func(c *agent.Config) {
		c.Server.Bus = &agent.BusConfig{Enabled: pointer.Of(true), MaxStorage: "128MiB", MaxMemory: "32MiB"}
	})
	defer s.Shutdown()

	// The API reports the bus of the agent's server.
	st, _, err := client.Operator().BusStatus("", nil)
	must.NoError(t, err)
	must.True(t, st.Enabled)
	must.False(t, st.Clustered)
	must.NotNil(t, st.JetStream)
	must.Eq(t, int64(128<<20), st.JetStream.MaxStorage)

	ui := cli.NewMockUi()
	cmd := &OperatorBusStatusCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{"-address=" + addr}), must.Sprint(ui.ErrorWriter.String()))
	out := ui.OutputWriter.String()
	must.StrContains(t, out, "standalone (single server)")
	must.StrContains(t, out, "Meta Leader")
	must.StrContains(t, out, st.Server)
	// The markup of the section titles is rendered, never printed.
	must.StrNotContains(t, out, "[bold]")
	must.StrNotContains(t, out, "[reset]")

	ui = cli.NewMockUi()
	cmd = &OperatorBusStatusCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{"-address=" + addr, "-json"}))
	var decoded api.BusStatus
	must.NoError(t, json.Unmarshal(ui.OutputWriter.Bytes(), &decoded))
	must.Eq(t, st.Server, decoded.Server)

	// Without the bus, the status says so.
	s2, _, addr2 := testServer(t, false, nil)
	defer s2.Shutdown()
	ui = cli.NewMockUi()
	cmd = &OperatorBusStatusCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{"-address=" + addr2}))
	must.StrContains(t, ui.OutputWriter.String(), "disabled")
}

func TestFormatBusStatus_FederationLinks(t *testing.T) {
	ci.Parallel(t)

	st := &api.BusStatus{
		Enabled: true,
		Server:  "us1",
		Cluster: "us",
		Domain:  "fed-us",
		JetStream: &api.BusJetStream{
			StreamDetails: []*api.BusStream{
				{Name: "FED_CAPACITY_us", Account: "FEDERATION", Replicas: 1, Leader: "us1"},
				{Name: "NORCA", Account: "NORCA", Replicas: 1, Leader: "us1"},
			},
		},
		FederationLinks: []*api.BusFederationLink{
			{Region: "eu", Server: "eu1", Address: "10.0.0.1:4652", Outgoing: true, RTT: "1ms"},
			{Region: "ap", Server: "ap1", Address: "10.0.0.2:4652", RTT: "2ms"},
		},
	}
	out := formatBusStatus(st)
	must.StrContains(t, out, "JetStream Domain")
	must.StrContains(t, out, "fed-us")
	must.StrContains(t, out, "Federation Links")
	must.StrContains(t, out, "Region")
	must.StrContains(t, out, "Direction")
	must.RegexMatch(t, regexp.MustCompile(`eu\s+eu1\s+10\.0\.0\.1:4652\s+out\s+1ms`), out)
	must.RegexMatch(t, regexp.MustCompile(`ap\s+ap1\s+10\.0\.0\.2:4652\s+in\s+2ms`), out)
	must.RegexMatch(t, regexp.MustCompile(`Name\s+Account\s+Replicas`), out)
	must.RegexMatch(t, regexp.MustCompile(`FED_CAPACITY_us\s+FEDERATION\s+1`), out)

	st.FederationLinks = nil
	out = formatBusStatus(st)
	must.StrContains(t, out, "No federation links")
	must.StrNotContains(t, out, "Federation Links")
}
