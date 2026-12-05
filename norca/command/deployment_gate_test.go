// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

// The rows of the gate: since when it waits, then the decision, by whom and
// when; nothing without a gate.
func TestFormatDeploymentGate(t *testing.T) {
	ci.Parallel(t)
	must.Nil(t, formatDeploymentGate(&api.Deployment{}))

	since := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC).UnixNano()
	waiting := formatDeploymentGate(&api.Deployment{Gate: &api.DeploymentGate{WaitingSince: since}})
	must.Len(t, 1, waiting)
	must.StrContains(t, waiting[0], "Approval Gate|waiting since")

	decided := formatDeploymentGate(&api.Deployment{Gate: &api.DeploymentGate{
		WaitingSince: since, Decision: api.DeploymentGateRejected, DecidedBy: "accessor-1", DecidedAt: since + int64(time.Hour),
	}})
	must.Eq(t, "Approval Gate|rejected", decided[0])
	must.SliceContains(t, decided, "Decided By|accessor-1")
}

// deployment status -monitor ends when the deployment waits for approval,
// with the commands that decide on it, and deployment status shows the gate.
func TestDeploymentStatusCommand_MonitorEndsAtGate(t *testing.T) {
	ci.Parallel(t)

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
	d.StatusDescription = structs.DeploymentStatusDescriptionWaitingForApproval
	d.Gate = &structs.DeploymentGate{WaitingSince: time.Now().UnixNano()}
	must.NoError(t, state.UpsertDeployment(1001, d))

	done := make(chan int, 1)
	ui := cli.NewMockUi()
	go func() {
		cmd := &DeploymentStatusCommand{Meta: Meta{Ui: ui}}
		done <- cmd.Run([]string{"-address=" + url, "-monitor", d.ID})
	}()
	select {
	case code := <-done:
		must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	case <-time.After(30 * time.Second):
		t.Fatal("the monitor did not end at the gate")
	}
	out := ui.OutputWriter.String()
	must.StrContains(t, out, "Approval Gate")
	must.StrContains(t, out, "waits for approval")
	must.StrContains(t, out, "norca deployment run "+d.ID[:8])
	must.StrContains(t, out, "norca deployment fail "+d.ID[:8])
}
