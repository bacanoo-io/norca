// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package testutil

import (
	"io"
	"net/http"
	"testing"

	"github.com/shoenig/test/must"
)

// As with a server, the first write sends the status and the headers.
func TestResponseRecorder_WriteSendsHeader(t *testing.T) {
	r := NewResponseRecorder()
	r.Header().Set("Early", "1")
	n, err := r.Write([]byte("body"))
	must.NoError(t, err)
	must.Eq(t, 4, n)
	r.Header().Set("Late", "1")
	r.WriteHeader(http.StatusTeapot)

	result := r.rr.Result()
	must.Eq(t, http.StatusOK, result.StatusCode)
	must.Eq(t, "1", result.Header.Get("Early"))
	must.Eq(t, "", result.Header.Get("Late"))

	body, err := io.ReadAll(r)
	must.NoError(t, err)
	must.Eq(t, "body", string(body))
}
