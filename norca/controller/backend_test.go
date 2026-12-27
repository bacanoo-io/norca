// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/shoenig/test/must"
)

// varServer answers the Variables API like the servers do for one path: a
// delete with check-and-set of a Variable that does not exist is a conflict
// whose body is a Variable without indexes.
type varServer struct {
	mu     sync.Mutex
	stored *api.Variable
}

func (s *varServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		if s.stored == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(s.stored)
	case http.MethodDelete:
		cas := r.URL.Query().Get("cas")
		switch {
		case s.stored == nil && cas != "":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(&api.Variable{Namespace: "default", Path: "crd/x/K/a"})
		case s.stored != nil && cas != "" && cas != "7":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(s.stored)
		default:
			s.stored = nil
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func TestAPIBackend_DeleteVariable(t *testing.T) {
	srv := &varServer{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	client, err := api.NewClient(&api.Config{Address: ts.URL})
	must.NoError(t, err)
	b := NewBackend(client)
	ctx := context.Background()

	// Deleting a missing Variable is not an error, with or without
	// check-and-set (as the VariablesAPI documents and the fake does).
	must.NoError(t, b.DeleteVariable(ctx, "default", "crd/x/K/a", 0))
	must.NoError(t, b.DeleteVariable(ctx, "default", "crd/x/K/a", 7))

	// A Variable that changed is still a conflict.
	srv.stored = &api.Variable{Namespace: "default", Path: "crd/x/K/a", CreateIndex: 5, ModifyIndex: 7,
		Items: api.VariableItems{"spec": "{}"}}
	must.ErrorIs(t, b.DeleteVariable(ctx, "default", "crd/x/K/a", 6), ErrConflict)
	must.NoError(t, b.DeleteVariable(ctx, "default", "crd/x/K/a", 7))
	must.Nil(t, srv.stored)
}

// jobServer answers job registrations like the servers do: a registration
// with EnforceIndex whose JobModifyIndex is not the stored one is refused
// with an error that starts with api.RegisterEnforceIndexErrPrefix.
type jobServer struct {
	mu     sync.Mutex
	stored uint64 // JobModifyIndex of the stored job, 0: none
	deny   bool
}

func (s *jobServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method != http.MethodPut || r.URL.Path != "/v1/jobs" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req api.JobRegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch {
	case s.deny:
		http.Error(w, "Permission denied", http.StatusForbidden)
	case req.EnforceIndex && req.JobModifyIndex != s.stored:
		http.Error(w, fmt.Sprintf("%s %d: job exists with conflicting job modify index: %d",
			api.RegisterEnforceIndexErrPrefix, req.JobModifyIndex, s.stored), http.StatusInternalServerError)
	default:
		s.stored += 10
		_ = json.NewEncoder(w).Encode(&api.JobRegisterResponse{JobModifyIndex: s.stored})
	}
}

func (s *jobServer) index() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stored
}

func TestAPIBackend_EnforceRegisterJob(t *testing.T) {
	srv := &jobServer{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	client, err := api.NewClient(&api.Config{Address: ts.URL})
	must.NoError(t, err)
	b := NewBackend(client)
	ctx := context.Background()
	id := "web"
	job := &api.Job{ID: &id}

	// Absent: a registration that expects a job is a conflict.
	must.ErrorIs(t, b.EnforceRegisterJob(ctx, job, 3), ErrConflict)
	must.NoError(t, b.EnforceRegisterJob(ctx, job, 0))
	must.Eq(t, 10, srv.index())

	// Present: no job expected, or another index, is a conflict.
	err = b.EnforceRegisterJob(ctx, job, 0)
	must.ErrorIs(t, err, ErrConflict)
	must.StrContains(t, err.Error(), api.RegisterEnforceIndexErrPrefix)
	must.ErrorIs(t, b.EnforceRegisterJob(ctx, job, 9), ErrConflict)
	must.NoError(t, b.EnforceRegisterJob(ctx, job, 10))
	must.Eq(t, 20, srv.index())

	// Other errors are not conflicts.
	srv.mu.Lock()
	srv.deny = true
	srv.mu.Unlock()
	err = b.EnforceRegisterJob(ctx, job, 20)
	must.Error(t, err)
	must.False(t, errors.Is(err, ErrConflict))
	must.Eq(t, http.StatusForbidden, statusCode(err))
}

// A server that takes a request and never answers does not hold the caller for
// ever: every request ends in time, a blocking query later than the others.
func TestAPIBackend_UnansweredRequest(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// The server notices that the client went only after it read the body.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer ts.Close()
	client, err := api.NewClient(&api.Config{Address: ts.URL})
	must.NoError(t, err)
	const request, wait = 100 * time.Millisecond, 400 * time.Millisecond
	b := &apiBackend{client: client, requestTimeout: request, waitTimeout: wait}
	kind := Kind{Group: "example.com", Kind: "Widget"}
	id := "j"

	for name, call := range map[string]func(ctx context.Context) error{
		"list variables": func(ctx context.Context) error {
			_, _, err := b.ListVariables(ctx, "default", "crd/", 0)
			return err
		},
		"write variable": func(ctx context.Context) error {
			_, err := b.WriteVariable(ctx, &api.Variable{Namespace: "default", Path: "x"})
			return err
		},
		"list objects": func(ctx context.Context) error {
			_, _, err := b.ListObjects(ctx, kind, "default", 0)
			return err
		},
		"list jobs": func(ctx context.Context) error {
			_, _, err := b.ListJobs(ctx, "default", 0)
			return err
		},
		"register job": func(ctx context.Context) error {
			return b.RegisterJob(ctx, &api.Job{ID: &id})
		},
		"report metrics": func(ctx context.Context) error {
			return b.ReportMetrics(ctx, &api.MetricsReport{Namespace: "default"})
		},
		"subscribe": func(ctx context.Context) error {
			_, err := b.Stream(ctx, "default", map[api.Topic][]string{api.TopicJob: {"*"}}, 1, true)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			must.Error(t, call(ctx))
			must.NoError(t, ctx.Err(), must.Sprint("the request had no time limit of its own"))
		})
	}

	t.Run("blocking query", func(t *testing.T) {
		start := time.Now()
		_, _, err := b.ListJobs(t.Context(), "default", 7)
		must.Error(t, err)
		must.GreaterEq(t, request+wait, time.Since(start))
	})
}

// The time limit of a subscription ends with the answer of the server: the
// stream itself has none.
func TestAPIBackend_StreamOutlivesTheTimeLimit(t *testing.T) {
	const request = 100 * time.Millisecond
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(w, "{}")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-time.After(3 * request):
			_, _ = fmt.Fprintln(w, `{"Index":7,"Events":[{"Topic":"Job","Type":"JobRegistered","Key":"j"}]}`)
		case <-r.Context().Done():
		}
	}))
	defer ts.Close()
	client, err := api.NewClient(&api.Config{Address: ts.URL})
	must.NoError(t, err)
	b := &apiBackend{client: client, requestTimeout: request}

	ch, err := b.Stream(t.Context(), "default", map[api.Topic][]string{api.TopicJob: {"*"}}, 0, false)
	must.NoError(t, err)
	events := <-ch
	must.NotNil(t, events)
	must.NoError(t, events.Err)
	must.Eq(t, uint64(7), events.Index)
}
