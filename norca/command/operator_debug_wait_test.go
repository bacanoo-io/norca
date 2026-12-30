// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
)

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A capture is complete before its list of files is written: everything that runs beside it has ended.
// A server that does not answer holds the command neither after an interrupt nor for ever.
func TestOperatorDebugCommand_WaitsForItsCaptures(t *testing.T) {
	ci.Parallel(t)
	// The capture takes 2 seconds. A round has 8 requests for each of the two servers, and the second one
	// begins after 0.9 seconds.
	const round, late = 16, 1500 * time.Millisecond
	// answersUntil lets the profiles from request number n on take another time, 0 for no answer.
	answersUntil := func(n int, after time.Duration) func(int) time.Duration {
		return func(request int) time.Duration {
			if request < n {
				return time.Millisecond
			}
			return after
		}
	}
	for name, tc := range map[string]struct {
		profile              func(request int) time.Duration
		monitorEnd, eventEnd time.Duration // how long the end of the stream takes
		interrupt            time.Duration
		longest              time.Duration
		captured             []string
		missing              []string
	}{
		"a late profile": {
			profile:  answersUntil(round, late),
			longest:  4 * time.Second,
			captured: []string{"one/profile_0000.prof", "one/heap.prof", "two/heap.prof", "one/profile_0001.prof"},
			missing:  []string{"two/profile_0001.prof", "one/profile_0002.prof"},
		},
		"a late monitor": {
			profile:    answersUntil(round, time.Millisecond),
			monitorEnd: late,
			longest:    4 * time.Second,
			captured:   []string{"two/profile_0001.prof"},
		},
		"a late end of the events": {
			profile:  answersUntil(round, time.Millisecond),
			eventEnd: late,
			longest:  4 * time.Second,
			captured: []string{"two/profile_0001.prof"},
		},
		"no answer": {
			profile:  answersUntil(round, 0),
			longest:  time.Minute,
			captured: []string{"one/profile_0000.prof", "one/heap.prof"},
			missing:  []string{"one/profile_0001.prof"},
		},
		"no answer in the second round, and an interrupt": {
			profile:   answersUntil(round+2, 0),
			interrupt: 1500 * time.Millisecond,
			longest:   1600 * time.Millisecond,
			captured:  []string{"one/profile_0001.prof", "one/goroutine-debug1.txt", "one/goroutine-debug2.txt", "one/heap.prof"},
		},
		"no answer at all, and an interrupt": {
			profile:   answersUntil(0, 0),
			interrupt: time.Second,
			longest:   1100 * time.Millisecond,
			missing:   []string{"one/profile_0000.prof", "one/heap.prof"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var profiles, open atomic.Int32
				transport := roundTripper(func(r *http.Request) (*http.Response, error) {
					body := "{}"
					switch path := r.URL.Path; {
					case path == "/v1/agent/monitor", path == "/v1/event/stream":
						open.Add(1)
						defer open.Add(-1)
						<-r.Context().Done()
						if path == "/v1/agent/monitor" {
							time.Sleep(tc.monitorEnd)
						} else {
							time.Sleep(tc.eventEnd)
						}
						return nil, r.Context().Err()
					case strings.HasPrefix(path, "/v1/agent/pprof/"):
						open.Add(1)
						defer open.Add(-1)
						var answer <-chan time.Time
						if wait := tc.profile(int(profiles.Add(1)) - 1); wait > 0 {
							answer = time.After(wait)
						}
						select {
						case <-answer:
							body = "content"
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					case path != "/v1/agent/self" && !strings.HasPrefix(path, "/v1/operator/"):
						body = "[]"
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})
				client, err := api.NewClient(&api.Config{Address: "http://server.test", HttpClient: &http.Client{Transport: transport}})
				must.NoError(t, err)
				cmd := &OperatorDebugCommand{
					Meta: Meta{Ui: cli.NewMockUi()}, collectDir: dir, opts: new(api.QueryOptions),
					consul: new(external), vault: new(external), members: new(api.ServerMembers), serverIDs: []string{"one", "two"},
					duration: 2 * time.Second, interval: time.Second, pprofDuration: time.Second, pprofInterval: 900 * time.Millisecond,
				}
				cmd.interrupted, cmd.interrupt = context.WithCancel(t.Context())
				defer cmd.interrupt()
				cmd.ctx, cmd.cancel = context.WithCancel(cmd.interrupted)
				if tc.interrupt > 0 {
					time.AfterFunc(tc.interrupt, cmd.interrupt)
				}

				start := time.Now()
				must.NoError(t, cmd.collect(client))
				must.LessEq(t, tc.longest, time.Since(start))
				must.Zero(t, open.Load(), must.Sprint("requests go on after the capture"))

				for _, file := range tc.captured {
					file = filepath.Join(serverDir, filepath.FromSlash(file))
					must.SliceContains(t, cmd.manifest, file)
					content, err := os.ReadFile(filepath.Join(dir, file))
					must.NoError(t, err)
					must.Eq(t, "content", string(content), must.Sprint(file))
				}
				for _, file := range tc.missing {
					must.SliceNotContains(t, cmd.manifest, filepath.Join(serverDir, filepath.FromSlash(file)))
				}
			})
		})
	}
}
