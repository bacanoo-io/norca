// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// The outcome of a release, as the servers answer it, names what the
// release holds after the operation: the client reads it under the name the
// servers write.
func TestRiggerOperationRelease_Holds(t *testing.T) {
	testutil.Parallel(t)

	const answer = `{"phase":"Succeeded","outcomes":[
		{"namespace":"norca-system","release":"pools","action":"upgrade","held":true,
		 "holds":["node-pool/batch: node pool","namespace/team: namespace"]},
		{"namespace":"norca-system","release":"quotas","action":"upgrade"}]}`

	var status RiggerOperationStatus
	must.NoError(t, json.Unmarshal([]byte(answer), &status))
	must.SliceLen(t, 2, status.Outcomes)
	must.True(t, status.Outcomes[0].Held)
	must.Eq(t, []string{"node-pool/batch: node pool", "namespace/team: namespace"}, status.Outcomes[0].Holds)
	must.SliceEmpty(t, status.Outcomes[1].Holds)

	// A release that holds nothing writes no key.
	raw, err := json.Marshal(status.Outcomes[1])
	must.NoError(t, err)
	must.StrNotContains(t, string(raw), "holds")
	raw, err = json.Marshal(status.Outcomes[0])
	must.NoError(t, err)
	must.StrContains(t, string(raw), `"holds":["node-pool/batch: node pool","namespace/team: namespace"]`)
}
