// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
)

// apiServiceSource is a ServiceSource over the HTTP API, as a server reads
// its own endpoints: the tests serve the cluster with httptest.
type apiServiceSource struct {
	client *api.Client
}

func (s apiServiceSource) ServiceJobIDs(ctx context.Context, namespace, name string) ([]string, error) {
	regs, _, err := s.client.Services().Get(name, query(ctx, namespace))
	if err != nil {
		return nil, notFound(err)
	}

	ids := make([]string, 0, len(regs))

	for _, reg := range regs {
		if reg != nil {
			ids = append(ids, reg.JobID)
		}
	}

	return ids, nil
}

func (s apiServiceSource) Releases(ctx context.Context, namespace string) ([]*api.Release, error) {
	rels, _, err := s.client.Releases().List(query(ctx, namespace))

	return rels, notFound(err)
}

func (s apiServiceSource) Revision(ctx context.Context, namespace, name string, n uint64) (*api.ReleaseRevision, error) {
	rev, _, err := s.client.Releases().Revision(name, n, query(ctx, namespace))

	return rev, notFound(err)
}

// newServiceInspector returns an inspector over the cluster of client.
func newServiceInspector(client *api.Client) *ServiceInspector {
	return NewServiceInspectorFrom(apiServiceSource{client: client})
}

// cacheName is the release and the job of the tests.
const cacheName = "cache"

func newServiceClient(t *testing.T, h http.HandlerFunc) *api.Client {
	t.Helper()

	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	client, err := api.NewClient(&api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	return client
}

func serveJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()

	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Error(err)
	}
}

// The services of a job: a task service without a check, a group service with
// one, the provider defaulted as the API does, the datacenters copied, and the
// lookup of a task with its namespace as written.
func TestServiceInspector_JobServices(t *testing.T) {
	t.Parallel()

	spec := `{
	  "ID": "cache", "Datacenters": ["dc1", "dc2"],
	  "TaskGroups": [{
	    "Name": "g",
	    "Services": [{"Name": "b", "Checks": [{"Type": "tcp"}]}, {"Name": "c", "Provider": "consul"}],
	    "Tasks": [{
	      "Name": "t",
	      "Services": [{"Name": "a"}],
	      "ServiceLookups": [{"Label": "db", "Service": "pg", "Namespace": "data", "Datacenters": ["dc2"]}]
	    }]
	  }]
	}`

	got, err := (&ServiceInspector{}).JobServices(t.Context(), host.Job{ID: cacheName, Spec: json.RawMessage(spec)})
	if err != nil {
		t.Fatal(err)
	}

	want := host.JobServices{
		Datacenters: []string{"dc1", "dc2"},
		Groups: []host.GroupServices{{Name: "g", Services: []host.ServiceDecl{
			{Name: "b", Provider: "nomad", HasChecks: true},
			{Name: "c", Provider: "consul"},
			{Name: "a", Provider: "nomad", TaskLevel: true},
		}}},
		Lookups: []host.LookupDecl{{Task: "t", Service: "pg", Namespace: "data", Datacenters: []string{"dc2"}}},
	}

	if !equalJobServices(got, want) {
		t.Errorf("services %+v, want %+v", got, want)
	}
}

func equalJobServices(a, b host.JobServices) bool {
	return a.Namespace == b.Namespace && slices.Equal(a.Datacenters, b.Datacenters) &&
		slices.EqualFunc(a.Groups, b.Groups, func(x, y host.GroupServices) bool {
			return x.Name == y.Name && slices.Equal(x.Services, y.Services)
		}) &&
		slices.EqualFunc(a.Lookups, b.Lookups, func(x, y host.LookupDecl) bool {
			return x.Task == y.Task && x.Service == y.Service && x.Namespace == y.Namespace &&
				slices.Equal(x.Datacenters, y.Datacenters)
		})
}

// The owners of a catalog name: the jobs that register it, each mapped to the
// release whose current revision holds a job of that ID; a job of no release
// has a nil Release. The releases are read once per namespace.
func TestServiceInspector_ServiceOwners(t *testing.T) {
	t.Parallel()

	var lists atomic.Int32

	client := newServiceClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/service/b":
			serveJSON(t, w, []*api.ServiceRegistration{
				{ServiceName: "b", JobID: "j2"}, {ServiceName: "b", JobID: "j1"}, {ServiceName: "b", JobID: "j1"},
			})
		case "/v1/releases":
			lists.Add(1)
			serveJSON(t, w, []*api.Release{
				{Namespace: "shop", Name: cacheName, Spec: &api.ReleaseSpec{Revision: 3}},
				{Namespace: "shop", Name: "empty"},
			})
		case "/v1/release/cache/revision/3":
			serveJSON(t, w, &api.ReleaseRevision{Resources: []*api.ReleaseResource{
				{Type: api.ReleaseResourceJob, Job: &api.Job{ID: new("j1")}},
				{Type: "quota"},
			}})
		default:
			http.NotFound(w, r)
		}
	})

	insp := newServiceInspector(client)

	for range 2 {
		got, err := insp.ServiceOwners(t.Context(), "shop", "b")
		if err != nil {
			t.Fatal(err)
		}

		want := []host.ServiceOwner{
			{JobID: "j1", Release: &host.ReleaseRef{Namespace: "shop", Name: cacheName}},
			{JobID: "j2"},
		}

		if !slices.EqualFunc(got, want, func(a, b host.ServiceOwner) bool {
			return a.JobID == b.JobID && (a.Release == nil) == (b.Release == nil) && (a.Release == nil || *a.Release == *b.Release)
		}) {
			t.Errorf("owners %+v, want %+v", got, want)
		}
	}

	if n := lists.Load(); n != 1 {
		t.Errorf("releases listed %d times, want 1 (cached per inspector)", n)
	}
}

// An unknown name has no owners and no error; a refusal of the token is the
// error of the call.
func TestServiceInspector_ServiceOwnersErrors(t *testing.T) {
	t.Parallel()

	client := newServiceClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/service/secret" {
			http.Error(w, "Permission denied", http.StatusForbidden)

			return
		}

		http.NotFound(w, r)
	})

	insp := newServiceInspector(client)

	owners, err := insp.ServiceOwners(t.Context(), "shop", "none")
	if err != nil || len(owners) != 0 {
		t.Errorf("owners %v, error %v, want none and nil", owners, err)
	}

	if _, err := insp.ServiceOwners(t.Context(), "shop", "secret"); err == nil {
		t.Error("an ACL refusal returned no error")
	}
}

// A name no job registers costs no read of the releases.
func TestServiceInspector_ServiceOwnersEmptyCatalog(t *testing.T) {
	t.Parallel()

	var lists atomic.Int32

	client := newServiceClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/service/new" {
			serveJSON(t, w, []*api.ServiceRegistration{})

			return
		}

		lists.Add(1)
		http.NotFound(w, r)
	})

	owners, err := newServiceInspector(client).ServiceOwners(t.Context(), "shop", "new")
	if err != nil || len(owners) != 0 {
		t.Errorf("owners %v, error %v, want none and nil", owners, err)
	}

	if n := lists.Load(); n != 0 {
		t.Errorf("%d other reads, want none", n)
	}
}
