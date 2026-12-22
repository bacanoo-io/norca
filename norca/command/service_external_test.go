// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

func TestServiceRegisterCommand_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &ServiceRegisterCommand{}
}

func TestServiceRegisterCommand_Run(t *testing.T) {
	ci.Parallel(t)

	srv, client, url := testServer(t, false, nil)
	defer srv.Shutdown()
	testutil.WaitForLeader(t, srv.Agent.RPC)

	// The general -address names the agent, -service-address the service.
	ui := cli.NewMockUi()
	cmd := &ServiceRegisterCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{"-address", url, "-service-address", "10.0.0.5", "-port", "5432", "legacy-pg"}),
		must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), `Registered external service "legacy-pg"`)

	regs, _, err := client.Services().Get("legacy-pg", nil)
	must.NoError(t, err)
	must.Len(t, 1, regs)
	must.Eq(t, "10.0.0.5", regs[0].Address)
	must.Eq(t, 5432, regs[0].Port)

	ui = cli.NewMockUi()
	cmd = &ServiceRegisterCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{"-address", url, "-alias", "db.example.com", "billing-db"}),
		must.Sprint(ui.ErrorWriter.String()))

	regs, _, err = client.Services().Get("billing-db", nil)
	must.NoError(t, err)
	must.Len(t, 1, regs)
	must.NotNil(t, regs[0].External)
	must.Eq(t, api.ExternalServiceKindAlias, regs[0].External.Kind)
	must.Eq(t, "db.example.com", regs[0].Address)
}

func TestServiceRegisterCommand_Fails(t *testing.T) {
	ci.Parallel(t)

	const want = "Exactly one of -service-address and -alias is required"
	for name, args := range map[string][]string{
		"neither": {"db"},
		"both":    {"-service-address", "10.0.0.5", "-alias", "db.example.com", "db"},
		// The address of the agent is not the address of the service.
		"agent address only": {"-address", "http://127.0.0.1:4646", "db"},
	} {
		t.Run(name, func(t *testing.T) {
			ui := cli.NewMockUi()
			cmd := &ServiceRegisterCommand{Meta: Meta{Ui: ui}}
			must.One(t, cmd.Run(args))
			must.StrContains(t, ui.ErrorWriter.String(), want)
		})
	}
}
