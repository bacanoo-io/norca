// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package noxssrw

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

// A type that a browser shows as a document of its own is sent as plain text.
func TestNoXSSResponseWriter_UnsafeTypes(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct{ name, start, want string }{
		{"html", "<html>", "text/plain"},
		{"xml", `<?xml version="1.0"?><x/>`, "text/plain"},
		{"text", "hello", "text/plain; charset=utf-8"},
	} {
		for _, size := range []int{len(tc.start), 1024} {
			rec := httptest.NewRecorder()
			w, closeWriter := NewResponseWriter(rec)
			body := tc.start + strings.Repeat(" ", size-len(tc.start))
			_, err := w.Write([]byte(body))
			must.NoError(t, err)
			_, err = closeWriter()
			must.NoError(t, err)
			must.Eq(t, tc.want, rec.Header().Get("Content-Type"), must.Sprintf("%s, %d bytes", tc.name, size))
			must.Eq(t, body, rec.Body.String())
		}
	}
}

// partialWriter takes only n bytes at first, and then everything.
type partialWriter struct {
	*httptest.ResponseRecorder
	n int
}

func (w *partialWriter) Write(p []byte) (int, error) {
	if n := w.n; n > 0 {
		w.n = 0
		_, _ = w.ResponseRecorder.Write(p[:n])
		return n, io.ErrShortWrite
	}
	return w.ResponseRecorder.Write(p)
}

// After a write that sent a part of the buffer, the next one sends the rest.
func TestNoXSSResponseWriter_PartialWrite(t *testing.T) {
	ci.Parallel(t)

	rec := &partialWriter{ResponseRecorder: httptest.NewRecorder(), n: 3}
	w, _ := NewResponseWriter(rec)
	_, err := w.Write([]byte("abcdef"))
	must.NoError(t, err)

	rest := []byte(strings.Repeat("x", 512))
	n, err := w.Write(rest)
	must.ErrorIs(t, err, io.ErrShortWrite)
	must.Zero(t, n)
	n, err = w.Write(rest)
	must.NoError(t, err)
	must.Eq(t, len(rest), n)
	must.Eq(t, "abcdef"+string(rest), rec.Body.String())
}
