// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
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
}
