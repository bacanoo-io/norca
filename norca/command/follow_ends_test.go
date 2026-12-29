// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// Streams that a server ends, as one that shuts down does, leave nothing to
// follow: the command shows what came and ends. While one of the two goes on,
// the command does as well.
func TestAllocLogsCommand_Follow_Ends(t *testing.T) {
	ci.Parallel(t)

	for _, last := range []string{api.FSLogNameStdout, api.FSLogNameStderr} {
		t.Run(last+" is the last", func(t *testing.T) {
			ci.Parallel(t)

			alloc := &api.Allocation{
				ID:        "5d3a1f6e-0a35-4d3f-9b0b-7f4d6f0c2a11",
				Namespace: api.DefaultNamespace,
				TaskGroup: "group1",
				Job:       testJob("ends"),
			}
			firstEnded := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/allocations":
					_ = json.NewEncoder(w).Encode([]*api.AllocationListStub{{ID: alloc.ID, Namespace: alloc.Namespace}})
				case "/v1/allocation/" + alloc.ID:
					_ = json.NewEncoder(w).Encode(alloc)
				case "/v1/client/fs/logs/" + alloc.ID:
					stream := r.URL.Query().Get("type")
					send := func(text string) {
						_ = json.NewEncoder(w).Encode(&api.StreamFrame{File: stream, Data: []byte(text)})
						w.(http.Flusher).Flush()
					}
					send(stream + " begins\n")
					if stream != last {
						close(firstEnded)
						return
					}
					<-firstEnded
					time.Sleep(100 * time.Millisecond)
					send(stream + " goes on\n")
				default:
					// The node of the allocation has no address, so the
					// streams go through this server.
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			var stdout, stderr bytes.Buffer // read when the command has ended
			cmd := &AllocLogsCommand{Meta: Meta{Ui: &cli.BasicUi{Writer: &stdout, ErrorWriter: &stderr}}}
			exited := make(chan int, 1)
			go func() { exited <- cmd.Run([]string{"-address=" + srv.URL, "-f", alloc.ID}) }()
			select {
			case code := <-exited:
				must.Zero(t, code, must.Sprint(stderr.String()))
			case <-time.After(testutil.Timeout(20 * time.Second)):
				t.Fatal("the command follows streams that have ended")
			}

			want := map[string]string{
				api.FSLogNameStdout: "stdout begins\n",
				api.FSLogNameStderr: "stderr begins\n",
			}
			want[last] += last + " goes on\n"
			must.Eq(t, want[api.FSLogNameStdout], stdout.String())
			must.Eq(t, want[api.FSLogNameStderr], stderr.String())
		})
	}
}

// The capture of the events ends with their stream, and keeps what came.
func TestOperatorDebugCommand_EventStreamEnds(t *testing.T) {
	ci.Parallel(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(&api.Events{Index: 7, Events: []api.Event{{Topic: api.TopicJob, Type: "JobRegistered", Index: 7}}})
	}))
	defer srv.Close()
	client, err := api.NewClient(&api.Config{Address: srv.URL})
	must.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), testutil.Timeout(20*time.Second))
	defer cancel()
	cmd := &OperatorDebugCommand{Meta: Meta{Ui: cli.NewMockUi()}, ctx: ctx, collectDir: t.TempDir(), opts: new(api.QueryOptions)}

	must.ErrorContains(t, cmd.captureEventStream(client), "EOF")
	must.NoError(t, ctx.Err())
	captured, err := os.ReadFile(cmd.path(clusterDir, "eventstream.json"))
	must.NoError(t, err)
	must.StrContains(t, string(captured), "JobRegistered")
	entries, err := os.ReadDir(cmd.collectDir)
	must.NoError(t, err)
	must.Len(t, 1, entries)
}
