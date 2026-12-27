// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// The end of the context ends the two queries that wait for a change, and is no
// message.
func TestNodes_MonitorDrain_Cancel(t *testing.T) {
	testutil.Parallel(t)

	for range 20 {
		waiting, ended := make(chan struct{}, 2), make(chan struct{}, 2)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Nomad-Index", "7")
			switch {
			case r.URL.Query().Get("index") != "":
				waiting <- struct{}{}
				<-r.Context().Done()
				ended <- struct{}{}
			case strings.HasSuffix(r.URL.Path, "/allocations"):
				_, _ = w.Write([]byte(`[{"ID":"a","ClientStatus":"running","Job":{"Type":"service"}}]`))
			default:
				_, _ = w.Write([]byte(`{"ID":"n","Status":"ready","DrainStrategy":{"Deadline":1}}`))
			}
		}))
		c, err := NewClient(&Config{Address: srv.URL})
		must.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		out := c.Nodes().MonitorDrain(ctx, "n", 0, false)
		<-waiting
		<-waiting

		cancel()
		for range 2 {
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				srv.CloseClientConnections()
				t.Fatal("a query goes on after the context ended")
			}
		}
		for msg := range out {
			t.Fatalf("message after the context ended: %s", msg)
		}
		srv.Close()
	}
}
