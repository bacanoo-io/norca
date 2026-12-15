// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger"
)

// fleetPartFiles are the files of the part fleet of a stack: its plain file
// and its module m of the version given.
func fleetPartFiles(version string) map[string]string {
	return map[string]string{
		fleetStack:                           fleetStackM,
		"parts/fleet/modules/m/metadata.hcl": strings.Replace(emptyModule, "1.0.0", version, 1),
		"parts/fleet/" + readerFile:          readerPolicy,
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
