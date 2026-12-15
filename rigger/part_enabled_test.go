// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger"
)

// fleetPartFiles are the files of the part fleet of a stack: its plain file
// and its module m of the version given.
func fleetPartFiles(version string) map[string]string {
	return map[string]string{
		fleetStack:                  fleetStackM,
		fleetModuleM:                strings.Replace(emptyModule, "1.0.0", version, 1),
		"parts/fleet/" + readerFile: readerPolicy,
	}
}

// fleetPart is the part block of the part fleet with its enabled.
func fleetPart(enabled string) string {
	return "\npart \"fleet\" {\n  source  = \"./parts/fleet\"\n  enabled = " + enabled + "\n}\n"
}

// fleetDisabled is the plan of a stack whose part fleet is disabled.
const fleetDisabled = "fleet:disabled fleet-m:disabled"

// A part with enabled = false disables every release of it, the release of
// its plain files too. One installed before stays installed, at its
// revision, with the warning of a disabled release whose module changed.
// enabled may read a variable that the file of the region of the stack
// sets: the part is on in one region and off in another.
func TestPart_Enabled(t *testing.T) {
	t.Parallel()

	t.Run("disabled", func(t *testing.T) {
		t.Parallel()

		for name, e := range plainEngines(t, newFakeCluster()) {
			if got := actions(planOf(t, e, plainStack(shopStack+fleetPart("false"), fleetPartFiles("1.0.0")), nil)); got != fleetDisabled {
				t.Errorf("%s: plan = %s, want %s", name, got, fleetDisabled)
			}
		}
	})

	t.Run("installed, then disabled", func(t *testing.T) {
		t.Parallel()

		for _, name := range evaluations {
			f := newFakeCluster()
			e := plainEngines(t, f)[name]

			if _, diags := e.ApplyStack(t.Context(), planOf(t, e, plainStack(shopStack+fleetPart("true"), fleetPartFiles("1.0.0")), nil),
				rigger.ApplyOptions{}); diags.HasErrors() {
				t.Fatal(diags)
			}

			checkKeptDisabled(t, name, e, f)
		}
	})

	t.Run("per region", func(t *testing.T) {
		t.Parallel()

		stack := "rigger {\n  name      = \"shop\"\n  namespace = \"apps\"\n}\n" + fleetPart("var.cache")
		files := plainStack(stack, fleetPartFiles("1.0.0"))
		files["s/variables.hcl"] = &fstest.MapFile{Data: []byte("variable \"cache\" {\n  type    = bool\n  default = false\n}\n")}
		files["s/regions/eu.vars.hcl"] = &fstest.MapFile{Data: []byte("cache = true\n")}

		expected := map[string]string{"eu": "fleet:install fleet-m:install", "us": fleetDisabled}

		for region, want := range expected {
			if got := actions(planOf(t, regionalEngine(t, newFakeCluster(), region, false), files, nil)); got != want {
				t.Errorf("plan in %s = %s, want %s", region, got, want)
			}
		}
	})
}

// checkKeptDisabled plans the stack of TestPart_Enabled, installed by e in
// f, with its part disabled: the releases stay at their revisions without
// a warning, then the plan with another version of the module m warns of
// it, and an apply with prune removes nothing.
func checkKeptDisabled(t *testing.T, name string, e *rigger.Engine, f *fakeCluster) {
	t.Helper()

	plan, warnings := planWarnings(t, e, plainStack(shopStack+fleetPart("false"), fleetPartFiles("1.0.0")))
	if got := actions(plan); got != fleetDisabled || plan.HasChanges(false) || len(warnings) != 0 {
		t.Errorf("%s: plan = %s (changes %t, warnings %q), want %s without changes or warnings", name, got, plan.HasChanges(false), warnings, fleetDisabled)
	}

	for _, rp := range plan.Releases {
		if rp.Revision != 1 {
			t.Errorf("%s: the disabled release %s is at revision %d, want the installed revision 1", name, rp.Release.Name, rp.Revision)
		}
	}

	plan, warnings = planWarnings(t, e, plainStack(shopStack+fleetPart("false"), fleetPartFiles("1.1.0")))
	if len(warnings) != 1 || !strings.Contains(warnings[0], "Disabled release not updated: The release fleet-m is disabled") {
		t.Errorf("%s: warnings = %q, want the one of the disabled release fleet-m", name, warnings)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Prune: true}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if len(f.removed) != 0 || len(f.releases) != 2 {
		t.Errorf("%s: removed = %v, releases = %d; want nothing removed", name, f.removed, len(f.releases))
	}
}

// publishedPart is the stack shop of namespace ops whose part fleet names
// the namespace of its module m by its variable namespace, as a published
// part the stack cannot edit may: the stack gives it enabled and ns.
func publishedPart(enabled, ns string) fstest.MapFS {
	stack := "rigger {\n  name      = \"shop\"\n  region    = \"eu\"\n  namespace = \"ops\"\n}\n" +
		"\npart \"fleet\" {\n  source  = \"./parts/fleet\"\n  enabled = " + enabled + "\n  values  = { namespace = \"" + ns + "\" }\n}\n"

	return plainStack(stack, map[string]string{
		fleetStack:                  "rigger {\n  name = \"fleet\"\n}\n\nmodule \"m\" {\n  source    = \"./modules/m\"\n  namespace = var.namespace\n}\n",
		"parts/fleet/variables.hcl": "variable \"namespace\" {\n  type = string\n}\n",
		fleetModuleM:                emptyModule,
	})
}

// applyPlan plans files with e and applies the plan, with prune or not.
func applyPlan(t *testing.T, e *rigger.Engine, files fstest.MapFS, prune bool) *rigger.StackPlan {
	t.Helper()

	plan := planOf(t, e, files, nil)
	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Prune: prune}); diags.HasErrors() {
		t.Fatal(diags)
	}

	return plan
}

// planRefs are the releases of a plan as action namespace/name.
func planRefs(plan *rigger.StackPlan) string {
	out := make([]string, 0, len(plan.Releases))
	for _, rp := range plan.Releases {
		out = append(out, fmt.Sprintf("%s %s/%s@%d", rp.Action, rp.Release.Namespace, rp.Release.Name, rp.Revision))
	}

	return strings.Join(out, ", ")
}

// A release of a disabled part whose namespace reads the values of the part
// has no known namespace: it stands for every release of its name the
// stack owns, in any namespace, each kept as disabled at its revision, and
// a prune removes none. When the stack owns none, it is disabled and
// nothing is installed. In this process and in a child evaluation alike.
func TestPart_EnabledNamespaceUnknown(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// installed are the namespaces the part was applied to before,
		// enabled and without prune.
		installed []string
		expected  string
	}{
		{name: "never installed", expected: "disabled ops/fleet-m@0"},
		{name: "installed in apps", installed: []string{"apps"}, expected: "disabled apps/fleet-m@1"},
		{name: "one name in two namespaces", installed: []string{"a", "b"}, expected: "disabled a/fleet-m@1, disabled b/fleet-m@1"},
	}

	for _, tt := range tests {
		for _, name := range evaluations {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				t.Parallel()

				f := newFakeCluster()
				e := plainEngines(t, f)[name]

				for _, ns := range tt.installed {
					applyPlan(t, e, publishedPart("true", ns), false)
				}

				plan := applyPlan(t, e, publishedPart("false", "elsewhere"), true)
				if got := planRefs(plan); got != tt.expected || plan.HasChanges(true) {
					t.Errorf("plan = %s (changes %t), want %s without changes", got, plan.HasChanges(true), tt.expected)
				}

				var kept []string
				for ref := range f.releases {
					kept = append(kept, ref.Namespace+"/"+ref.Name)
				}

				slices.Sort(kept)

				if len(f.removed) != 0 || len(kept) != len(tt.installed) {
					t.Errorf("after the apply with prune: removed %v, releases %v; want the %d installed kept", f.removed, kept, len(tt.installed))
				}
			})
		}
	}
}
