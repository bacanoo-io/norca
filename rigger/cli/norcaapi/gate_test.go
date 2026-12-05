// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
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

// An apply that ended at an approval gate says so with its revision.
func TestReleases_ApplyAwaitingApproval(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body := &api.ReleaseApplyResponse{Revision: 1, Release: &api.Release{Status: &api.ReleaseStatus{
			Phase: api.ReleasePhaseDeployed,
			Conditions: []*api.ReleaseCondition{{
				Type: api.ReleaseConditionReady, Status: "Unknown", Reason: api.ReleaseReadyAwaitingApproval,
				Message: "deployment d1 of job default/web waits for approval (norca deployment run d1)",
			}},
		}}}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)

	client, err := api.NewClient(&api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	rev, err := NewReleases(client).Apply(t.Context(), host.ApplyRequest{Release: host.ReleaseRef{Namespace: stackNamespace, Name: diffRelease}})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(rev.Gate, "waits for approval: ") || !strings.Contains(rev.Gate, "norca deployment run d1") {
		t.Errorf("gate %q, want that the deployment waits for approval", rev.Gate)
	}
}
