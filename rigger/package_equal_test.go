// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"bytes"
	"log/slog"
	"reflect"
	"testing"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

// planned is what a plan says of a release, for comparing plans.
type planned struct {
	Release host.ReleaseRef
	Action  rigger.ReleaseAction
	Module  host.ModuleRef
	Digest  string
}

// plannedOf is what plan says of each of its releases.
func plannedOf(plan *rigger.StackPlan) []planned {
	out := make([]planned, 0, len(plan.Releases))
	for _, r := range plan.Releases {
		out = append(out, planned{Release: r.Release, Action: r.Action, Module: r.Module, Digest: r.Digest})
	}

	return out
}

// planPackage loads a package with an engine over f that fetches nothing,
// and plans it.
func planPackage(t *testing.T, f *fakeCluster, p *rigger.Package) (*rigger.Engine, *rigger.StackPlan) {
	t.Helper()

	e, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	s, diags := e.LoadStackFiles(t.Context(), p.Archive)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	plan, diags := e.PlanStack(t.Context(), s, nil)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return e, plan
}

// A published stack packed from its directory, as a client sends it, and
// fetched by its name with PackageByName, as the servers resolve a stack
// named by reference, is one package: the same sources, the same bytes and
// the same plan against one cluster (one resolver for both).
func TestPackage_SameAsByName(t *testing.T) {
	t.Parallel()

	tree := dataWithWeb(t)
	e := newSyncEngine(t, tree)

	fromDir, diags := e.Package(t.Context(), tree, "stacks/data")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	byName, diags := e.PackageByName(t.Context(), "acme/data", "~> 1.0")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if !reflect.DeepEqual(fromDir.Manifest.Sources, byName.Manifest.Sources) {
		t.Errorf("the sources of the package of the directory:\n%+v\nby name:\n%+v", fromDir.Manifest.Sources, byName.Manifest.Sources)
	}

	if kinds := []string{fromDir.Manifest.Sources[0].Kind, fromDir.Manifest.Sources[1].Kind}; kinds[0] != rigger.SourceLocal || kinds[1] != rigger.SourceGit {
		t.Errorf("the kinds of the sources are %v, want local and git", kinds)
	}

	if !bytes.Equal(fromDir.Archive, byName.Archive) {
		t.Error("the archives of the package of the directory and by name differ")
	}

	// Applied from the directory, the stack by name changes nothing: the
	// plans of both are one.
	f := newFakeCluster()

	first, plan := planPackage(t, f, fromDir)
	if _, diags := first.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	_, again := planPackage(t, f, fromDir)
	_, other := planPackage(t, f, byName)

	if got, want := plannedOf(other), plannedOf(again); !reflect.DeepEqual(got, want) {
		t.Errorf("the plan of the package by name:\n%+v\nof the directory:\n%+v", got, want)
	}

	for _, r := range again.Releases {
		if r.Action != rigger.ActionUnchanged {
			t.Errorf("the release %s of the stack applied is planned as %s, want unchanged", r.Release.Name, r.Action)
		}
	}
}
