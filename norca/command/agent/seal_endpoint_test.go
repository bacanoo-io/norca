// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// An unseal request for another region is refused, with or without a server:
// every region is its own cluster. The server of the agent is the default of
// the own region, named or not.
func TestHTTP_OperatorUnseal_OtherRegionRefused(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, nil, func(s *TestAgent) {
		body := func() *operatorUnsealBody { return &operatorUnsealBody{Reset: true} }

		for _, query := range []string{"?region=other", "?region=other&server_id=x"} {
			req, err := http.NewRequest(http.MethodPost, "/v1/operator/unseal"+query, encodeReq(body()))
			must.NoError(t, err)
			_, err = s.Server.OperatorUnsealRequest(httptest.NewRecorder(), req)
			must.ErrorContains(t, err, structs.RegionNotServedMsg("other"), must.Sprint(query))
		}

		for _, query := range []string{"", "?region=" + s.Config.Region} {
			req, err := http.NewRequest(http.MethodPost, "/v1/operator/unseal"+query, encodeReq(body()))
			must.NoError(t, err)
			_, err = s.Server.OperatorUnsealRequest(httptest.NewRecorder(), req)
			if err != nil {
				must.StrNotContains(t, err.Error(), "server_id is required")
				must.StrNotContains(t, err.Error(), "is not served here")
			}
		}
	})
}
