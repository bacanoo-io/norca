// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
)

// The end of the input is not the end of the session. The answer that ends it is the error.
func TestAllocations_Console(t *testing.T) {
	testutil.Parallel(t)
	queries := make(chan url.Values, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/client/allocation/a/console" {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		queries <- r.URL.Query()
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var typed []byte
		for {
			var in ExecStreamingInput
			if conn.ReadJSON(&in) != nil {
				return
			}
			if in.Stdin == nil {
				continue
			}
			typed = append(typed, in.Stdin.Data...)
			if in.Stdin.Close {
				break
			}
		}
		_ = conn.WriteJSON(ExecStreamingOutput{Stdout: &ExecStreamingIOOperation{Data: append(typed, "!"...)}})
		_ = conn.WriteMessage(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "the VM has ended"))
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(&Config{Address: srv.URL, Namespace: "prod"})
	must.NoError(t, err)

	for _, takeOver := range []bool{false, true} {
		var out strings.Builder
		err = c.Allocations().Console(t.Context(), &Allocation{ID: "a", NodeID: "n"}, "web", takeOver,
			strings.NewReader("root\r"), &out, nil)
		must.EqError(t, err, "the VM has ended")
		must.Eq(t, "root\r!", out.String())
		query := <-queries
		must.Eq(t, "web", query.Get("task"))
		must.Eq(t, "prod", query.Get("namespace"))
		must.Eq(t, takeOver, query.Get("take_over") == "true")
	}
	must.EqError(t, c.Allocations().Console(t.Context(), &Allocation{ID: "a", NodeID: "n"}, "web", false,
		strings.NewReader("x"), io.Discard, nil), "the VM has ended")
}
