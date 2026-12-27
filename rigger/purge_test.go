// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"slices"
	"strings"
	"testing"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

const purgeCounts = "2 secret(s), 1 secret engine(s)"

// onlyDB is twoReleases without the release app.
var onlyDB = strings.Replace(twoReleases, "module \"app\" {\n  source = \"./modules/app\"\n  values = { db = module.db.service }\n}\n", "", 1)

// purgeStack is a cluster with the stack of both releases.
func purgeStack(t *testing.T) (*fakeCluster, *rigger.Engine) {
	t.Helper()

	f := newFakeCluster()
	e := stackEngine(t, f)

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	return f, e
}

func wantPurgeNeeded(t *testing.T, got string) {
	t.Helper()

	for _, want := range []string{"namespace of-app", purgeCounts, "--purge-secrets"} {
		if !strings.Contains(got, want) {
			t.Errorf("the error does not say %q: %s", want, got)
		}
	}
}

// A release that a prune removes shows the secrets that go with its namespace,
// and they go only when asked to.
func TestApplyStack_PurgeOfARemovedRelease(t *testing.T) {
	t.Parallel()

	f, e := purgeStack(t)
	f.purges = map[string]string{appRelease: purgeCounts}
	plan := planOf(t, e, stackFiles(onlyDB), nil)

	app := plan.Releases[1]
	if app.Action != rigger.ActionRemove || len(app.Changes) != 1 || app.Changes[0].Purge != purgeCounts {
		t.Fatalf("plan of app = %+v, want the purge shown", app)
	}

	if out, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() || !out[1].Skipped {
		t.Fatalf("apply without prune = %+v, %v; want the release kept", out, diags)
	}

	out, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Prune: true})
	wantPurgeNeeded(t, diags.Error())

	if len(out) != 0 || len(f.removed) != 0 {
		t.Errorf("the refused apply did %+v and removed %v, want nothing", out, f.removed)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Prune: true, PurgeSecrets: true}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if !slices.Equal(f.purged, []string{appRelease}) || !slices.Equal(f.removed, []string{appRelease}) {
		t.Errorf("purged %v, removed %v; want app in both", f.purged, f.removed)
	}
}

// So for an upgrade that drops a namespace, before any release is written. The
// word goes only with the release whose plan showed secrets.
func TestApplyStack_PurgeOfAnUpgrade(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	f.purges = map[string]string{appRelease: purgeCounts}
	e := stackEngine(t, f)
	plan := planOf(t, e, stackFiles(twoReleases), nil)

	out, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{})
	wantPurgeNeeded(t, diags.Error())

	if len(out) != 0 || len(f.releases) != 0 || len(f.secrets) != 0 {
		t.Errorf("the refused apply did %+v, want nothing", out)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{PurgeSecrets: true}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if !slices.Equal(f.purged, []string{appRelease}) {
		t.Errorf("purged %v, want app only", f.purged)
	}
}

func TestApplyInstall_Purge(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	rp := &rigger.ReleasePlan{
		Release: host.ReleaseRef{Namespace: testNamespace, Name: appRelease}, Action: rigger.ActionUpgrade,
		Changes: []host.Change{{Kind: resource.KindNamespace, Name: "of-app", Action: host.ActionDelete, Purge: purgeCounts}},
	}

	_, err := stackEngine(t, f).ApplyInstall(t.Context(), rp, rigger.ApplyOptions{})
	if err == nil {
		t.Fatal("ApplyInstall() deletes secrets without being asked to")
	}

	wantPurgeNeeded(t, err.Error())

	if _, err := stackEngine(t, f).ApplyInstall(t.Context(), rp, rigger.ApplyOptions{PurgeSecrets: true}); err != nil {
		t.Fatal(err)
	}

	if len(f.purged) != 1 {
		t.Error("the word to delete the secrets did not reach the servers")
	}
}

// A destroy removes nothing when it would delete secrets it was not asked to.
func TestDestroyStack_Purge(t *testing.T) {
	t.Parallel()

	f, e := purgeStack(t)
	f.purges = map[string]string{appRelease: purgeCounts}

	s, diags := e.LoadStack(t.Context(), stackFiles(twoReleases), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	removed, err := e.DestroyStack(t.Context(), s, rigger.DestroyOptions{})
	if err == nil || len(removed) != 0 || len(f.removed) != 0 {
		t.Fatalf("DestroyStack() = %v, %v; want it refused before it removes anything", removed, err)
	}

	wantPurgeNeeded(t, err.Error())

	if removed, err := e.DestroyStack(t.Context(), s, rigger.DestroyOptions{PurgeSecrets: true}); err != nil || len(removed) != 2 {
		t.Fatalf("DestroyStack() = %v, %v; want both removed", removed, err)
	}

	if !slices.Contains(f.purged, appRelease) {
		t.Error("the word to delete the secrets did not reach the servers")
	}
}
