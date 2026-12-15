// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
)

// selfPath ends the path of the agent's own endpoint.
const selfPath = "/agent/self"

// requestWait is how long a test waits for a request of Info to reach its
// server. The request before it may take long on a machine that scans
// local connections (20 seconds were seen on Windows).
const requestWait = 2 * time.Minute

// writeSelf answers /v1/agent/self as an agent of Norca 0.3.0.
func writeSelf(t *testing.T, w http.ResponseWriter) {
	t.Helper()

	body := &api.AgentSelf{
		Config:       map[string]any{"Version": map[string]any{"Version": "1.6.5"}},
		NorcaVersion: "0.3.0",
	}
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Error(err)
	}
}

// The version of a cluster is Norca's, not that of the API it is
// compatible with (Config.Version).
func TestCluster_InfoVersion(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, selfPath) {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		writeSelf(t, w)
	}))
	t.Cleanup(srv.Close)

	client, err := api.NewClient(&api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	info, err := NewCluster(client).Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if info.Version != "0.3.0" {
		t.Errorf("version = %q, want 0.3.0, that of Norca", info.Version)
	}
}

// Info asks the agent only: the features of the servers are not a fact of
// the cluster (the servers check requires { features } in their dry run),
// so a release API that fails or is missing does not fail Info (R66).
func TestCluster_InfoAgentOnly(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, selfPath) {
			writeSelf(t, w)

			return
		}

		http.Error(w, "no cluster leader", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	client, err := api.NewClient(&api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := NewCluster(client).Info(t.Context()); err != nil {
		t.Errorf("Info() = %v, want the facts of the agent", err)
	}
}

// hangingCluster is the client of a cluster that never answers the request
// whose path ends with hangs: it waits until its client gives up, or the
// test ends, and is told on the channel. The other requests are answered as
// /v1/agent/self.
func hangingCluster(t *testing.T, hangs string) (*api.Client, <-chan struct{}) {
	t.Helper()

	release := make(chan struct{})
	hung := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, hangs) {
			writeSelf(t, w)

			return
		}

		select {
		case hung <- struct{}{}:
		default:
		}

		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))

	// Close waits for the requests: one whose client never gave up is let
	// go first.
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	client, err := api.NewClient(&api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	return client, hung
}

// endsWithin waits for the end of a call, for d at most. A machine that
// stood still for longer than d has both the end and the time when it goes
// on: the end is waited for a little longer, so that it wins.
func endsWithin[T any](done <-chan T, d time.Duration) (T, bool) {
	select {
	case v := <-done:
		return v, true
	case <-time.After(d):
	}

	select {
	case v := <-done:
		return v, true
	case <-time.After(5 * time.Second):
		var none T

		return none, false
	}
}

// Info ends when its context is done, while its request waits for the
// cluster.
func TestCluster_Info_Cancelled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// hangs ends the path of the request that is never answered.
		hangs string
	}{
		{name: "the agent does not answer", hangs: selfPath},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client, hung := hangingCluster(t, tt.hangs)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			done := make(chan error, 1)

			go func() {
				_, err := NewCluster(client).Info(ctx)
				done <- err
			}()

			select {
			case <-hung:
			case err := <-done:
				t.Fatalf("Info() = %v before a request hung", err)
			case <-time.After(requestWait):
				t.Fatal("no request reached the server")
			}

			cancel()

			err, ended := endsWithin(done, 10*time.Second)
			if !ended {
				t.Fatal("Info still waits for the cluster after its context was cancelled")
			}

			if !errors.Is(err, context.Canceled) {
				t.Errorf("Info() = %v, want the error of the cancelled context", err)
			}
		})
	}
}

// The region of the servers comes from /v1/regions, which needs no token;
// /v1/agent/self, which needs agent:read, is not asked.
func TestCluster_Region(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, body, want string
	}{
		{name: "the region of the servers", body: `["eu-1"]`, want: "eu-1"},
		{name: "none named", body: `[]`, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/regions" {
					http.Error(w, "Permission denied", http.StatusForbidden)

					return
				}

				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(srv.Close)

			client, err := api.NewClient(&api.Config{Address: srv.URL})
			if err != nil {
				t.Fatal(err)
			}

			got, err := NewCluster(client).Region(t.Context())
			if err != nil {
				t.Fatal(err)
			}

			if got != tt.want {
				t.Errorf("Region() = %q, want %q", got, tt.want)
			}
		})
	}
}

// A refused /v1/regions is an error that says what was asked.
func TestCluster_RegionError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no cluster leader", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	client, err := api.NewClient(&api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	_, err = NewCluster(client).Region(t.Context())
	if err == nil || !strings.Contains(err.Error(), "the region of the servers") {
		t.Errorf("Region() = %v, want the error of the servers' region", err)
	}
}
