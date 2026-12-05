// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

func TestDeploymentRunCommand_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &DeploymentRunCommand{}
}

func TestDeploymentRunCommand_Fails(t *testing.T) {
	ci.Parallel(t)
	ui := cli.NewMockUi()
	cmd := &DeploymentRunCommand{Meta: Meta{Ui: ui}}

	must.One(t, cmd.Run([]string{"some", "bad", "args"}))
	must.StrContains(t, ui.ErrorWriter.String(), commandErrorText(cmd))
	ui.ErrorWriter.Reset()

	must.One(t, cmd.Run([]string{"-address=nope", "12"}))
	must.StrContains(t, ui.ErrorWriter.String(), "Error retrieving deployment")
}

func TestDeploymentRunCommand_Run(t *testing.T) {
	ci.Parallel(t)

	// No scheduler: it would end the deployment of the mock job.
	srv, _, url := testServer(t, false, func(c *agent.Config) {
		c.Server.NumSchedulers = pointer.Of(0)
	})
	defer srv.Shutdown()
	testutil.WaitForLeader(t, srv.Agent.RPC)

	state := srv.Agent.Server().State()
	job := mock.Job()
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
	d := mock.Deployment()
	d.JobID = job.ID
	d.Status = structs.DeploymentStatusPending
	d.Gate = &structs.DeploymentGate{WaitingSince: 1}
	must.NoError(t, state.UpsertDeployment(1001, d))

	ui := cli.NewMockUi()
	cmd := &DeploymentRunCommand{Meta: Meta{Ui: ui}}
	code := cmd.Run([]string{"-address=" + url, "-detach", d.ID[:8]})
	must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "approved")

	out, err := state.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.Eq(t, structs.DeploymentStatusRunning, out.Status)
	must.Eq(t, structs.DeploymentGateApproved, out.Gate.Decision)

	// Approving it again changes nothing.
	ui = cli.NewMockUi()
	cmd = &DeploymentRunCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{"-address=" + url, "-detach", d.ID}), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "was approved before")

	// A deployment without an approval gate can't be run.
	plain := mock.Deployment()
	plain.JobID = job.ID
	plain.Status = structs.DeploymentStatusPending
	must.NoError(t, state.UpsertDeployment(1002, plain))
	ui = cli.NewMockUi()
	cmd = &DeploymentRunCommand{Meta: Meta{Ui: ui}}
	must.One(t, cmd.Run([]string{"-address=" + url, "-detach", plain.ID}))
	must.StrContains(t, ui.ErrorWriter.String(), "no approval gate")
}
