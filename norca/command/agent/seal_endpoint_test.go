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

// A rewrap to shares is two requests: the answer of the first has the shares and the ID, which the
// second one confirms.
func TestHTTP_KeyringConfirmRewrap(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		request := func(method, path string, body any) (any, error) {
			req, err := http.NewRequest(method, "/v1/operator/keyring/"+path, encodeReq(body))
			must.NoError(t, err)
			return s.Server.KeyringRequest(httptest.NewRecorder(), req)
		}
		out, err := request(http.MethodPost, "rewrap?to=shares", nil)
		must.NoError(t, err)
		resp := out.(structs.KeyringRewrapResponse)
		must.True(t, resp.Config.Rewrap.Unconfirmed)

		_, err = request(http.MethodGet, "rewrap/confirm", nil)
		must.ErrorContains(t, err, ErrInvalidMethod)
		for id, status := range map[string]int{"": http.StatusBadRequest, "another": http.StatusConflict} {
			_, err = request(http.MethodPost, "rewrap/confirm", structs.KeyringRewrapConfirmRequest{RewrapID: id})
			code, _ := errCodeFromHandler(err)
			must.Eq(t, status, code)
		}
		for range 2 {
			_, err = request(http.MethodPost, "rewrap/confirm", structs.KeyringRewrapConfirmRequest{RewrapID: resp.RewrapID})
			must.NoError(t, err)
		}
	})
}
