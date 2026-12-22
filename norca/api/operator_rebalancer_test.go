// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// TestOperator_RebalancerStatus_BlockedWork checks that the client reads the
// trigger and the blocked work of a reply of a server.
func TestOperator_RebalancerStatus_BlockedWork(t *testing.T) {
	testutil.Parallel(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Mode": "active", "Config": {"Trigger": "blocked"}, "LastPass": {
			"Plans": [{"NodeID": "n1", "BlockedWork": "default/web/api@3"}],
			"BlockedWork": [{
				"Namespace": "default", "JobID": "web", "Group": "api", "JobVersion": 3, "Priority": 70,
				"Since": "2026-12-22T10:00:00Z", "State": "held", "NodeID": "n1", "NodeName": "node-1",
				"HeldUntil": "2026-12-22T16:00:00Z", "Reason": "the drain for it runs"
			}],
			"BlockedWorkDropped": 4, "BlockedWorkChecked": true}}`))
	}))
	defer srv.Close()
	client, err := NewClient(&Config{Address: srv.URL})
	must.NoError(t, err)

	st, _, err := client.Operator().RebalancerStatus(nil)

	must.NoError(t, err)
	must.Eq(t, "blocked", st.Config.Trigger)
	must.Eq(t, "default/web/api@3", st.LastPass.Plans[0].BlockedWork)
	must.Eq(t, 4, st.LastPass.BlockedWorkDropped)
	must.True(t, st.LastPass.BlockedWorkChecked)
	since := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	must.Eq(t, []*RebalancerBlockedWork{{
		Namespace: "default", JobID: "web", Group: "api", JobVersion: 3, Priority: 70, Since: since,
		State: RebalancerWorkHeld, NodeID: "n1", NodeName: "node-1", HeldUntil: since.Add(6 * time.Hour),
		Reason: "the drain for it runs",
	}}, st.LastPass.BlockedWork)
}
