// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// namespaceResources are the resources of a release that writes the
// namespaces names, with the description desc.
func namespaceResources(desc string, names ...string) []*structs.ReleaseResource {
	out := make([]*structs.ReleaseResource, 0, len(names))
	for _, name := range names {
		out = append(out, &structs.ReleaseResource{
			Type: structs.ReleaseResourceNamespace, Namespace: &structs.Namespace{Name: name, Description: desc},
		})
	}
	return out
}

// unownedChanges are the resources a dry run marks as live and owned by no
// release, as "<type>/<name>".
func unownedChanges(changes []*structs.ReleaseResourceChange) []string {
	var out []string
	for _, c := range changes {
		if c.Unowned {
			out = append(out, c.Type+"/"+c.Name)
		}
	}
	return out
}

// A federation run takes no live resource that no release and no tenant
// owns unless it is asked to (TakeOwnership, the adopt of its binding); its
// dry run marks such a resource. Without Federation a release takes it as
// before.
func TestReleaseApply_FederationRefusesUnowned(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	// team is made by hand, fresh does not exist.
	must.NoError(t, c.srv.State().UpsertNamespaces(900, []*structs.Namespace{
		{Name: "team", Description: "by hand"}, {Name: "solo", Description: "by hand"},
	}))
	namespaceDesc := func(name string) string {
		ns, err := c.srv.State().NamespaceByName(nil, name)
		must.NoError(t, err)
		must.NotNil(t, ns)
		return ns.Description
	}
	owned := func(rel *structs.Release) []string {
		var out []string
		for _, ref := range rel.Status.Resources {
			out = append(out, ref.Type+"/"+ref.Name)
		}
		return out
	}
	federation := func(takeOwnership, dryRun bool) (*structs.ReleaseApplyResponse, error) {
		return c.apply("default", "fed", &structs.ReleaseApplyRequest{
			Pack:          &structs.ReleasePack{Name: "fed"},
			Resources:     namespaceResources("of the federation", "team", "fresh"),
			Federation:    true,
			TakeOwnership: takeOwnership,
			DryRun:        dryRun,
		})
	}

	// Without adopt: a conflict that names team only, and nothing written.
	_, err := federation(false, false)
	must.Eq(t, 409, errCode(t, err))
	must.ErrorContains(t, err, "namespace/team")
	must.StrNotContains(t, err.Error(), "fresh")
	must.Nil(t, c.get("default", "fed"))
	must.Eq(t, "by hand", namespaceDesc("team"))
	fresh, err := c.srv.State().NamespaceByName(nil, "fresh")
	must.NoError(t, err)
	must.Nil(t, fresh)

	// The plan, which asks as a take-over would, shows team as taken.
	resp, err := federation(true, true)
	must.NoError(t, err)
	must.Eq(t, []string{"namespace/team"}, unownedChanges(resp.Changes))

	// With adopt the release takes team; then it is the release's own.
	_, err = federation(true, false)
	must.NoError(t, err)
	must.SliceContainsAll(t, []string{"namespace/team", "namespace/fresh"}, owned(c.get("default", "fed")))
	must.Eq(t, "of the federation", namespaceDesc("team"))
	_, err = federation(false, false)
	must.NoError(t, err)
	resp, err = federation(false, true)
	must.NoError(t, err)
	must.SliceEmpty(t, unownedChanges(resp.Changes))

	// Without Federation a release takes it as before, and its plan marks
	// nothing.
	plain := &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "plain"}, Resources: namespaceResources("plain", "solo")}
	plain.DryRun = true
	resp, err = c.apply("default", "plain", plain)
	must.NoError(t, err)
	must.SliceEmpty(t, unownedChanges(resp.Changes))
	plain.DryRun = false
	_, err = c.apply("default", "plain", plain)
	must.NoError(t, err)
	must.Eq(t, []string{"namespace/solo"}, owned(c.get("default", "plain")))
	must.Eq(t, "plain", namespaceDesc("solo"))

	// A resource of another release and one of a tenant are no unowned
	// ones: a federation run gets their own conflicts.
	waitTenantKind(t, c.srv)
	tc := &certTest{t: t, s: c.srv, token: c.token}
	_, err = tc.apply("", structs.TenantKind, "t-fed", map[string]any{"namespace": map[string]any{"name": "tenant-ns"}})
	must.NoError(t, err)
	waitTenant(tc, "t-fed", "ready", tenantReady)
	for _, tt := range []struct{ name, namespace, want string }{
		{name: "another release's", namespace: "solo", want: "belong to other releases"},
		{name: "a tenant's", namespace: "tenant-ns", want: `belongs to the tenant "t-fed"`},
	} {
		_, err = c.apply("default", "fed-other", &structs.ReleaseApplyRequest{
			Pack:       &structs.ReleasePack{Name: "fed-other"},
			Resources:  namespaceResources("of the federation", tt.namespace),
			Federation: true,
		})
		must.Eq(t, 409, errCode(t, err), must.Sprint(tt.name))
		must.ErrorContains(t, err, tt.want, must.Sprint(tt.name))
		must.StrNotContains(t, err.Error(), "no release owns", must.Sprint(tt.name))
	}
}

// The dry run of a federation run does not tell whether a Variables entry
// the token may only write exists, as its plan does not: it marks nothing.
// The apply refuses the entry that exists and no release owns.
func TestReleaseApply_FederationWriteOnlyVariable(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()
	must.NoError(t, store.UpsertNamespaces(900, []*structs.Namespace{{Name: "a"}}))
	writeOnly := mock.CreatePolicyAndToken(t, store, 1000, "a-write-only", `
namespace "a" {
  policy = "write"
  object "rigger.norca.io/Release" { capabilities = ["read", "write"] }
  variables {
    path "*" { capabilities = ["write"] }
  }
}`)

	// An entry of that path exists, written by hand.
	var varReply structs.VariablesApplyResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Variables.Apply", &structs.VariablesApplyRequest{
		Op: structs.VarOpSet,
		Var: &structs.VariableDecrypted{
			VariableMetadata: structs.VariableMetadata{Namespace: "a", Path: "config/app"},
			Items:            map[string]string{"k": "by hand"},
		},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "a", AuthToken: c.token},
	}, &varReply))

	apply := func(dryRun bool) (*structs.ReleaseApplyResponse, error) {
		return c.applyAs(writeOnly.SecretID, "a", "vars", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "vars"}, Federation: true, DryRun: dryRun,
			Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceVariable, Variable: &structs.VariableDecrypted{
				VariableMetadata: structs.VariableMetadata{Path: "config/app"},
				Items:            map[string]string{"k": "of the federation"},
			}}},
		})
	}

	resp, err := apply(true)
	must.NoError(t, err)
	must.SliceEmpty(t, unownedChanges(resp.Changes))

	_, err = apply(false)
	must.Eq(t, 409, errCode(t, err))
	must.ErrorContains(t, err, "variable/a/config/app")
}
