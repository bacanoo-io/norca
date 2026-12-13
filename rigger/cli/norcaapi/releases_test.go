// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// A request of the engine becomes a release request of the manager rigger,
// with the stack in Owner and the digest in InputDigest; adopt is passed on.
func TestApplyRequest_OwnerManagerDigest(t *testing.T) {
	t.Parallel()

	req := host.ApplyRequest{
		Release: host.ReleaseRef{Namespace: "default", Name: "web"},
		Module:  host.ModuleRef{Name: "web", Version: "0.1.0", Digest: "sha256:module"},
		Digest:  "sha256:release",
		Owner:   stackNamespace + "/platform",
		Adopt:   true,
	}

	out, err := applyRequest(req)
	if err != nil {
		t.Fatal(err)
	}

	if out.Pack.Manager != api.ReleaseManagerRigger || out.InputDigest != "sha256:release" || out.ValuesHash != "" || !out.Adopt {
		t.Errorf("manager %q, input digest %q, values hash %q, adopt %v", out.Pack.Manager, out.InputDigest, out.ValuesHash, out.Adopt)
	}

	want := api.ReleaseOwner{Kind: api.ReleaseOwnerKindStack, Namespace: stackNamespace, Name: "platform"}
	if out.Owner == nil || *out.Owner != want {
		t.Errorf("owner %+v", out.Owner)
	}

	req.Owner, req.Adopt = "", false

	out, err = applyRequest(req)
	if err != nil {
		t.Fatal(err)
	}

	if out.Owner != nil || out.Description != ownDesc || out.Adopt {
		t.Errorf("a release of no stack: owner %+v, description %q, adopt %v", out.Owner, out.Description, out.Adopt)
	}
}

// The commit of the module goes into the release, and comes back with the
// module of a revision.
func TestApplyRequest_Commit(t *testing.T) {
	t.Parallel()

	out, err := applyRequest(host.ApplyRequest{
		Release: host.ReleaseRef{Namespace: stackNamespace, Name: shop},
		Module:  host.ModuleRef{Name: shop, Version: "0.1.0", Digest: "sha256:module", Commit: "0123abc"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if out.Pack.Commit != "0123abc" {
		t.Errorf("the release records the commit %q, want that of the module", out.Pack.Commit)
	}

	if back := moduleRef(out.Pack); back.Commit != "0123abc" {
		t.Errorf("the module of a revision has the commit %q, want the recorded one", back.Commit)
	}
}

// shop is the stack of the tests of ownerOf, stackNamespace its namespace;
// dataNamespace is the namespace of a release of the tests of the mapping.
const (
	shop           = "shop"
	stackNamespace = "apps"
	dataNamespace  = "data"
)

// The owner is the field Owner, by namespace and name; a description is
// not read. The digest of a revision without InputDigest is its ValuesHash.
func TestOwnerOfAndRevision(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		owner *api.ReleaseOwner
		want  string
	}{
		{"stack", &api.ReleaseOwner{Kind: api.ReleaseOwnerKindStack, Namespace: stackNamespace, Name: shop}, stackNamespace + "/" + shop},
		{"installed alone", nil, ""},
		{"another kind", &api.ReleaseOwner{Kind: "other", Namespace: stackNamespace, Name: "x"}, ""},
	}
	for _, tc := range cases {
		if got := ownerOf(tc.owner); got != tc.want {
			t.Errorf("%s: owner %q, want %q", tc.name, got, tc.want)
		}
	}

	ref := host.ReleaseRef{Namespace: "default", Name: "web"}

	old := revision(ref, &api.ReleaseRevision{Revision: 1, Spec: &api.ReleaseRevisionSpec{ValuesHash: "sha256:old", Description: "rigger stack shop"}})
	if old.Digest != "sha256:old" || old.Owner != "" {
		t.Errorf("a revision without the fields: digest %q, owner %q", old.Digest, old.Owner)
	}

	now := revision(ref, &api.ReleaseRevision{Revision: 2, Spec: &api.ReleaseRevisionSpec{
		ValuesHash: "sha256:pack", InputDigest: "sha256:new",
		Owner: &api.ReleaseOwner{Kind: api.ReleaseOwnerKindStack, Namespace: stackNamespace, Name: shop},
	}})
	if now.Digest != "sha256:new" || now.Owner != stackNamespace+"/"+shop {
		t.Errorf("digest %q, owner %q", now.Digest, now.Owner)
	}
}

// A change the servers did not check because the token may not write the
// resource is no refusal: it is not checked, without an error (review of
// fix/rigger-review-2026-12-01, item B6). A real refusal keeps its error.
func TestPlanOf_NotChecked(t *testing.T) {
	t.Parallel()

	const notChecked = "the token may not write job"

	resp := &api.ReleaseApplyResponse{Changes: []*api.ReleaseResourceChange{
		{Type: string(resource.KindJob), Name: "db", Action: string(host.ActionUpdate), Error: "Permission denied", NotChecked: notChecked},
		{Type: string(resource.KindJob), Name: cacheName, Action: string(host.ActionCreate), Error: "missing driver"},
	}}

	plan := PlanOf(host.ReleaseRef{Namespace: dataNamespace, Name: "db"}, resp)

	if len(plan.Changes) != 2 {
		t.Fatalf("changes = %+v", plan.Changes)
	}

	if c := plan.Changes[0]; c.Error != "" || c.NotChecked != notChecked {
		t.Errorf("a change the token may not write = %+v, want not checked and no error", c)
	}

	if c := plan.Changes[1]; c.Error != "missing driver" || c.NotChecked != "" {
		t.Errorf("a refused change = %+v, want its error", c)
	}
}

// unchanged is the action of a change the servers would not make.
const unchanged = "unchanged"

// The namespace and the ACL policy that the federation tests find owned by
// no release or held, and the object they find held.
const (
	teamNamespace = "team"
	teamPolicy    = "team-read"
	heldObject    = "web"
)

// The answer of a dry run keeps what the servers say of the release: their
// warnings, and the namespace and the owning release of a change. An
// unchanged resource of another release is kept, as the apply takes it over;
// another unchanged one is left out.
func TestPlanOf_WarningsAndOwners(t *testing.T) {
	t.Parallel()

	const owner = dataNamespace + "/old-db"

	resp := &api.ReleaseApplyResponse{
		Warnings: []string{`the namespace "data" does not exist yet: its resources are not checked`},
		Changes: []*api.ReleaseResourceChange{
			{Type: string(resource.KindJob), Namespace: dataNamespace, Name: "db", Action: string(host.ActionUpdate), Owner: owner},
			{Type: string(resource.KindACLPolicy), Name: "db-read", Action: string(host.ActionCreate)},
			{Type: string(resource.KindJob), Namespace: dataNamespace, Name: cacheName, Action: unchanged, Owner: owner},
			{Type: string(resource.KindACLPolicy), Name: "db-write", Action: unchanged},
		},
	}

	plan := PlanOf(host.ReleaseRef{Namespace: dataNamespace, Name: "db"}, resp)

	if !slices.Equal(plan.Warnings, resp.Warnings) {
		t.Errorf("warnings = %q, want %q", plan.Warnings, resp.Warnings)
	}

	want := []host.Change{
		{Kind: resource.KindJob, Namespace: dataNamespace, Name: "db", Action: host.ActionUpdate, Owner: owner},
		{Kind: resource.KindACLPolicy, Name: "db-read", Action: host.ActionCreate},
		{Kind: resource.KindJob, Namespace: dataNamespace, Name: cacheName, Action: unchanged, Owner: owner},
	}

	if len(plan.Changes) != len(want) {
		t.Fatalf("changes = %+v, want %+v", plan.Changes, want)
	}

	for i, c := range plan.Changes {
		if w := want[i]; c.Kind != w.Kind || c.Namespace != w.Namespace || c.Name != w.Name || c.Owner != w.Owner {
			t.Errorf("change %d = %+v, want %+v", i, c, w)
		}
	}
}

// The warnings of an apply come back with the revision it made.
func TestReleases_ApplyWarnings(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "not here", http.StatusMethodNotAllowed)

			return
		}

		body := &api.ReleaseApplyResponse{Revision: 2, Warnings: []string{`quota "q" is in use`}}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)

	client, err := api.NewClient(&api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	rev, err := NewReleases(client).Apply(t.Context(), host.ApplyRequest{Release: host.ReleaseRef{Namespace: stackNamespace, Name: shop}})
	if err != nil {
		t.Fatal(err)
	}

	if rev.Number != 2 || len(rev.Warnings) != 1 || rev.Warnings[0] != `quota "q" is in use` {
		t.Errorf("revision %d with warnings %q, want 2 with the warning of the servers", rev.Number, rev.Warnings)
	}
}

// Adopt of the engine is Adopt of the release API, TakeOwnership its
// TakeOwnership: the engine asks for the take-over of the release and of
// the resources of other releases apart, each where the plan showed it
// (review R64; review of fix/rigger-review-2026-12-01, item B7).
func TestApplyRequest_AdoptAndTakeOwnership(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name               string
		adopt, takeOwnship bool
	}{
		{name: "neither"},
		{name: "release", adopt: true},
		{name: "resources", takeOwnship: true},
		{name: "both", adopt: true, takeOwnship: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			out, err := applyRequest(host.ApplyRequest{
				Release: host.ReleaseRef{Namespace: stackNamespace, Name: shop}, Adopt: tt.adopt, TakeOwnership: tt.takeOwnship,
			})
			if err != nil {
				t.Fatal(err)
			}

			if out.Adopt != tt.adopt || out.TakeOwnership != tt.takeOwnship {
				t.Errorf("Adopt %v, TakeOwnership %v; want %v, %v", out.Adopt, out.TakeOwnership, tt.adopt, tt.takeOwnship)
			}
		})
	}
}

// A federation run reaches the release API with its request, and the dry
// run's mark of a resource no release owns reaches the plan, also of an
// unchanged resource: an apply takes it over.
func TestFederation_MappedBothWays(t *testing.T) {
	t.Parallel()

	for _, in := range []host.ApplyRequest{{}, {Federation: true}, {Federation: true, PruneGuarded: true}} {
		in.Release = host.ReleaseRef{Namespace: stackNamespace, Name: shop}

		out, err := applyRequest(in)
		if err != nil {
			t.Fatal(err)
		}

		if out.Federation != in.Federation || out.PruneGuarded != in.PruneGuarded {
			t.Errorf("Federation %v, PruneGuarded %v; want %v, %v", out.Federation, out.PruneGuarded, in.Federation, in.PruneGuarded)
		}
	}

	resp := &api.ReleaseApplyResponse{Changes: []*api.ReleaseResourceChange{
		{Type: string(resource.KindNamespace), Name: teamNamespace, Action: unchanged, Unowned: true},
		{Type: string(resource.KindNamespace), Name: "kept", Action: unchanged},
		{Type: string(resource.KindACLPolicy), Name: teamPolicy, Action: string(host.ActionUpdate), Unowned: true},
	}}

	plan := PlanOf(host.ReleaseRef{Namespace: dataNamespace, Name: "db"}, resp)

	want := []host.Change{
		{Kind: resource.KindNamespace, Name: teamNamespace, Action: unchanged, Unowned: true},
		{Kind: resource.KindACLPolicy, Name: teamPolicy, Action: host.ActionUpdate, Unowned: true},
	}
	if !slices.EqualFunc(plan.Changes, want, func(a, b host.Change) bool {
		return a.Kind == b.Kind && a.Name == b.Name && a.Action == b.Action && a.Unowned == b.Unowned
	}) {
		t.Errorf("changes = %+v, want %+v", plan.Changes, want)
	}
}

// namespaceHeld is the reason the servers hold the removal of a namespace.
const namespaceHeld = "namespace"

// What a federation run holds reaches the engine: a held change of a plan
// with its reason, and the held resources of the status of a release as
// those of its current revision.
func TestHeld_Mapped(t *testing.T) {
	t.Parallel()

	resp := &api.ReleaseApplyResponse{Changes: []*api.ReleaseResourceChange{
		{Type: string(resource.KindNamespace), Name: teamNamespace, Action: string(host.ActionDelete), Held: true, HeldReason: namespaceHeld},
		{Type: string(resource.KindACLPolicy), Name: teamPolicy, Action: string(host.ActionDelete)},
	}}

	plan := PlanOf(host.ReleaseRef{Namespace: dataNamespace, Name: "db"}, resp)
	if len(plan.Changes) != 2 || !plan.Changes[0].Held || plan.Changes[0].HeldReason != namespaceHeld || plan.Changes[1].Held {
		t.Errorf("changes = %+v, want the namespace held for its reason and the policy not", plan.Changes)
	}

	rel := &api.Release{
		Namespace: dataNamespace, Name: "db", Spec: &api.ReleaseSpec{Revision: 2},
		Status: &api.ReleaseStatus{Phase: host.StatusDeployed, Resources: []*api.ReleaseResourceRef{
			{Type: string(resource.KindNamespace), Name: teamNamespace, Held: true, HeldReason: namespaceHeld},
			{Type: "object", Namespace: "apps", Name: heldObject, Held: true, HeldReason: "deleting it stops work"},
			{Type: "acl-policy", Name: teamPolicy},
		}},
	}

	want := []string{"namespace/team: " + namespaceHeld, "object/apps/web: deleting it stops work"}
	if got := CurrentOf(rel).Held; !slices.Equal(got, want) {
		t.Errorf("held = %v, want %v", got, want)
	}
}
