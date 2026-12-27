// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// The whole of a short stream, which ends before it is read, is shown.
func TestAllocFSCommand_followFile_Short(t *testing.T) {
	ci.Parallel(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/client/fs/stream/") {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, strings.Repeat(`{"Data":"aGVsbG8=","File":"x"}`, 8))
	}))
	t.Cleanup(srv.Close)
	client, err := api.NewClient(&api.Config{Address: srv.URL, Region: "global"})
	must.NoError(t, err)

	for range 20 {
		r, err := (&AllocFSCommand{}).followFile(client, &api.Allocation{ID: "a", NodeID: "n"}, "x", api.OriginStart, 0, -1)
		must.NoError(t, err)
		data, err := io.ReadAll(r)
		must.NoError(t, err)
		must.Eq(t, strings.Repeat("hello", 8), string(data))
		must.NoError(t, r.Close())
	}
}
