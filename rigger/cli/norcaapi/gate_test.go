// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
)

// The state of an approval gate comes from the Ready condition of the
// release: only its reasons of a gate say anything.
func TestGateState(t *testing.T) {
	t.Parallel()

	status := func(reason, msg string) *api.ReleaseStatus {
		return &api.ReleaseStatus{Conditions: []*api.ReleaseCondition{{
			Type: api.ReleaseConditionReady, Reason: reason, Message: msg,
		}}}
	}

	cases := []struct {
		status *api.ReleaseStatus
		want   string
	}{
		{status: &api.ReleaseStatus{}, want: ""},
		{status: status("Deployed", ""), want: ""},
		{status: status("NotWaited", "the operation did not wait"), want: ""},
		{status: status(api.ReleaseReadyAwaitingApproval, "deployment d1 waits"), want: "waits for approval: deployment d1 waits"},
		{status: status(api.ReleaseReadyRejected, "deployment d1 was rejected"), want: "rejected: deployment d1 was rejected"},
		{status: status(api.ReleaseReadyDeploymentFailed, "deployment d1 failed"), want: "deployment failed after the approval: deployment d1 failed"},
		{status: status(api.ReleaseReadySuperseded, "deployment d1 was cancelled"), want: "superseded, the version was replaced by a newer one: deployment d1 was cancelled"},
	}
	for _, c := range cases {
		if got := GateState(c.status); got != c.want {
			t.Errorf("GateState = %q, want %q", got, c.want)
		}
	}
}
