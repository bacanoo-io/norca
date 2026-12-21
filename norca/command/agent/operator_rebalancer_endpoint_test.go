// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestHTTP_OperatorRebalancer(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, nil, func(s *TestAgent) {
		do := func(method, path, body string) *httptest.ResponseRecorder {
			req, err := http.NewRequest(method, path, strings.NewReader(body))
			must.NoError(t, err)
			resp := httptest.NewRecorder()
			s.Server.mux.ServeHTTP(resp, req)
			return resp
		}

		// The status of a server without a rebalancer.
		req, err := http.NewRequest(http.MethodGet, "/v1/operator/rebalancer", nil)
		must.NoError(t, err)
		resp := httptest.NewRecorder()
		obj, err := s.Server.OperatorRebalancerStatus(resp, req)
		must.NoError(t, err)
		st, ok := obj.(*structs.RebalancerStatus)
		must.True(t, ok)
		must.Eq(t, structs.RebalancerModeOff, st.Mode)

		must.Eq(t, http.StatusMethodNotAllowed, do(http.MethodDelete, "/v1/operator/rebalancer", "").Code)
		must.Eq(t, http.StatusMethodNotAllowed, do(http.MethodGet, "/v1/operator/rebalancer/move", "").Code)

		must.Eq(t, http.StatusNotFound,
			do(http.MethodPut, "/v1/operator/rebalancer/move", `{"NodeID":"7f8d3a2e-0000-0000-0000-000000000000"}`).Code)
		must.Eq(t, http.StatusBadRequest, do(http.MethodPut, "/v1/operator/rebalancer/move", `{}`).Code)
	})
}
