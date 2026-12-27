// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package webhook_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/controller/webhook"
	"github.com/shoenig/test/must"
)

func post(t *testing.T, url string, body string) (*http.Response, *webhook.Review) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	must.NoError(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	var out webhook.Review
	must.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return resp, &out
}

func reviewBody(t *testing.T, req *webhook.Request) string {
	b, err := json.Marshal(&webhook.Review{APIVersion: webhook.APIVersion, Kind: webhook.Kind, Request: req})
	must.NoError(t, err)
	return string(b)
}

func TestValidating(t *testing.T) {
	type spec struct {
		Size int `json:"size"`
	}
	h := webhook.Validating(func(_ context.Context, req *webhook.Request) ([]string, error) {
		var s spec
		if err := req.Object.DecodeSpec(&s); err != nil {
			return nil, err
		}
		if s.Size > 3 {
			return []string{"big"}, errors.New("size must be at most 3")
		}
		return []string{"ok " + req.Operation}, nil
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	_, out := post(t, srv.URL, reviewBody(t, &webhook.Request{UID: "a", Operation: "create",
		Object: &webhook.Object{Spec: json.RawMessage(`{"size": 2}`)}}))
	must.Eq(t, webhook.APIVersion, out.APIVersion)
	must.Eq(t, "a", out.Response.UID)
	must.True(t, out.Response.Allowed)
	must.Eq(t, []string{"ok create"}, out.Response.Warnings)

	_, out = post(t, srv.URL, reviewBody(t, &webhook.Request{UID: "b", Operation: "update",
		Object: &webhook.Object{Spec: json.RawMessage(`{"size": 5}`)}}))
	must.False(t, out.Response.Allowed)
	must.Eq(t, "size must be at most 3", out.Response.Message)

	// Bad requests.
	resp, _ := post(t, srv.URL, `{`)
	must.Eq(t, http.StatusBadRequest, resp.StatusCode)
	resp, _ = post(t, srv.URL, `{"api_version": "x"}`)
	must.Eq(t, http.StatusBadRequest, resp.StatusCode)
	getResp, err := http.Get(srv.URL)
	must.NoError(t, err)
	getResp.Body.Close()
	must.Eq(t, http.StatusMethodNotAllowed, getResp.StatusCode)
}

func TestDefaulting(t *testing.T) {
	h := webhook.Defaulting(func(_ context.Context, req *webhook.Request, spec map[string]any) ([]string, error) {
		if spec["deny"] == true {
			return nil, errors.New("denied")
		}
		if _, ok := spec["size"]; !ok {
			spec["size"] = 1
		}
		return nil, nil
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	_, out := post(t, srv.URL, reviewBody(t, &webhook.Request{UID: "a", Operation: "create",
		Object: &webhook.Object{Spec: json.RawMessage(`{"name": "x"}`)}}))
	must.True(t, out.Response.Allowed)
	var patch []map[string]any
	must.NoError(t, json.Unmarshal(out.Response.Patch, &patch))
	must.Eq(t, []map[string]any{{"op": "add", "path": "/spec/size", "value": float64(1)}}, patch)

	// No change, no patch.
	_, out = post(t, srv.URL, reviewBody(t, &webhook.Request{UID: "b", Operation: "update",
		Object: &webhook.Object{Spec: json.RawMessage(`{"size": 2}`)}}))
	must.True(t, out.Response.Allowed)
	must.Len(t, 0, out.Response.Patch)

	_, out = post(t, srv.URL, reviewBody(t, &webhook.Request{UID: "c", Operation: "update",
		Object: &webhook.Object{Spec: json.RawMessage(`{"deny": true}`)}}))
	must.False(t, out.Response.Allowed)

	// A review without an object is a failure of the webhook.
	resp, _ := post(t, srv.URL, reviewBody(t, &webhook.Request{UID: "d", Operation: "create"}))
	must.Eq(t, http.StatusInternalServerError, resp.StatusCode)
}

// The patch holds the fields that the function changed, and nothing else: the
// others keep every digit.
func TestDefaulting_PatchOfTheChangedFields(t *testing.T) {
	for name, tc := range map[string]struct {
		spec   string
		change func(spec map[string]any)
		patch  string
	}{
		"a new field beside a large integer": {
			spec:   `{"id": 9007199254740993}`,
			change: func(spec map[string]any) { spec["class"] = "x" },
			patch:  `[{"op":"add","path":"/spec/class","value":"x"}]`,
		},
		"inside of a field with a large integer": {
			spec:   `{"a": {"id": 9007199254740993, "b": 1}, "c": 1}`,
			change: func(spec map[string]any) { spec["a"].(map[string]any)["b"] = 2 },
			patch:  `[{"op":"replace","path":"/spec/a","value":{"b":2,"id":9007199254740993}}]`,
		},
		"added, changed and removed": {
			spec: `{"a": 1, "b": 1, "c": 1}`,
			change: func(spec map[string]any) {
				spec["a"], spec["d"] = nil, []int{1}
				delete(spec, "b")
			},
			patch: `[{"op":"replace","path":"/spec/a","value":null},{"op":"remove","path":"/spec/b"},{"op":"add","path":"/spec/d","value":[1]}]`,
		},
		"a name with the characters of a pointer": {
			spec:   `{}`,
			change: func(spec map[string]any) { spec["a/b~c"] = true },
			patch:  `[{"op":"add","path":"/spec/a~1b~0c","value":true}]`,
		},
		"set to the same number": {
			spec:   `{"size": 2}`,
			change: func(spec map[string]any) { spec["size"] = 2 },
		},
		"no spec": {
			spec:   `null`,
			change: func(spec map[string]any) { spec["size"] = 1 },
			patch:  `[{"op":"add","path":"/spec","value":{"size":1}}]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(webhook.Defaulting(func(_ context.Context, _ *webhook.Request, spec map[string]any) ([]string, error) {
				tc.change(spec)
				return nil, nil
			}))
			defer srv.Close()
			_, out := post(t, srv.URL, `{"request":{"uid":"u","operation":"create","object":{"spec":`+tc.spec+`}}}`)
			must.True(t, out.Response.Allowed)
			must.Eq(t, tc.patch, string(out.Response.Patch))
		})
	}
}

// A spec that has no JSON is a failure of the webhook. It must not replace the
// spec of the user with something else.
func TestDefaulting_SpecWithoutJSON(t *testing.T) {
	srv := httptest.NewServer(webhook.Defaulting(func(_ context.Context, _ *webhook.Request, spec map[string]any) ([]string, error) {
		spec["ratio"] = math.NaN()
		return nil, nil
	}))
	defer srv.Close()
	resp, _ := post(t, srv.URL, reviewBody(t, &webhook.Request{UID: "a", Operation: "create",
		Object: &webhook.Object{Spec: json.RawMessage(`{"id": 1}`)}}))
	must.Eq(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestServe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- webhook.Serve(ctx, ln, webhook.Validating(func(context.Context, *webhook.Request) ([]string, error) { return nil, nil }))
	}()
	resp, err := http.Post("http://"+ln.Addr().String(), "application/json",
		bytes.NewReader([]byte(reviewBody(t, &webhook.Request{UID: "x", Object: &webhook.Object{}}))))
	must.NoError(t, err)
	resp.Body.Close()
	must.Eq(t, http.StatusOK, resp.StatusCode)
	cancel()
	select {
	case err := <-done:
		must.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not stop")
	}
	must.Error(t, webhook.ListenAndServeTLS(context.Background(), "127.0.0.1:0", "missing.pem", "missing-key.pem", nil))
}

// failingListener fails every Accept.
type failingListener struct{ net.Listener }

func (failingListener) Accept() (net.Conn, error) { return nil, errors.New("accept failed") }

// A failing Serve does not leave its shutdown goroutine behind.
func TestServe_FailureDoesNotLeak(t *testing.T) {
	before := runtime.NumGoroutine()
	for range 20 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		must.NoError(t, err)
		must.Error(t, webhook.Serve(context.Background(), failingListener{ln}, http.NotFoundHandler()))
		ln.Close()
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	must.LessEq(t, before, runtime.NumGoroutine())
}

// Serve returns only after the requests in progress finished.
func TestServe_WaitsForRequests(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	started, release := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- webhook.Serve(ctx, ln, h) }()

	reqDone := make(chan int, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			reqDone <- 0
			return
		}
		resp.Body.Close()
		reqDone <- resp.StatusCode
	}()
	<-started
	cancel()
	select {
	case <-done:
		t.Fatal("Serve returned with a request in progress")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		must.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not stop")
	}
	must.Eq(t, http.StatusNoContent, <-reqDone)
}
