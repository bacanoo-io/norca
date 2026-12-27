// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package noxssrw

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// TestNoXSSResponseWriter_Close asserts that closing the writer sends what is
// in its buffer, and that it leaves the response alone when nothing was
// written, so that the status of an error still arrives.
func TestNoXSSResponseWriter_Close(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name    string
		handler func(http.ResponseWriter)
		status  int
		body    string
	}{
		{
			name:    "nothing written",
			handler: func(http.ResponseWriter) {},
			status:  http.StatusForbidden,
			body:    "Permission denied",
		},
		{
			name:    "an empty write",
			handler: func(w http.ResponseWriter) { _, _ = w.Write(nil) },
			status:  http.StatusForbidden,
			body:    "Permission denied",
		},
		{
			name:    "a short text",
			handler: func(w http.ResponseWriter) { _, _ = io.WriteString(w, "<html>") },
			status:  http.StatusOK,
			body:    "<html>Permission denied",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(resp http.ResponseWriter, _ *http.Request) {
				w, closeWriter := NewResponseWriter(resp)
				tc.handler(w)
				_, err := closeWriter()
				must.NoError(t, err)

				// What the HTTP API does when a handler returned an error
				resp.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(resp, "Permission denied")
			}))
			defer srv.Close()

			resp, err := http.Get(srv.URL)
			must.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			must.NoError(t, err)
			must.Eq(t, tc.status, resp.StatusCode)
			must.Eq(t, tc.body, string(body))
			must.StrHasPrefix(t, "text/plain", resp.Header.Get("Content-Type"))
		})
	}
}
