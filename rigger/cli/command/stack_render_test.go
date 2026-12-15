// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// fleetFiles is a repository with the fleet, a stack of a module and a plain
// file whose values differ per region, and the region stack eu over it as
// a part.
func fleetFiles() map[string]string {
	return map[string]string{
		".git/HEAD":                         "ref: refs/heads/main\n",
		"fleet/stack.hcl":                   "rigger {\n  name = \"fleet\"\n}\n\nmodule \"store\" {\n  source = \"./modules/store\"\n  values = { size = var.size }\n}\n",
		"fleet/variables.hcl":               "variable \"size\" {\n  default = 1\n}\n",
		"fleet/regions/eu.vars.hcl":         "size = 3\n",
		"fleet/regions/us.vars.hcl":         "size = 2\n",
		"fleet/reader.acl.hcl":              "policy \"reader\" {\n  rules = \"namespace \\\"default\\\" { policy = \\\"read\\\" }\"\n}\n",
		"fleet/modules/store/metadata.hcl":  "module {\n  name    = \"store\"\n  version = \"1.0.0\"\n}\n",
		"fleet/modules/store/variables.hcl": "variable \"size\" {}\n",
		"fleet/modules/store/store.var.hcl": "variable \"store\" {\n  path = \"apps/store\"\n\n  items {\n    size = var.size\n  }\n}\n",
		"eu/stack.hcl":                      "rigger {\n  name = \"eu\"\n}\n\npart \"fleet\" {\n  source = \"../fleet\"\n}\n",
		"eu/ops.acl.hcl":                    "policy \"ops\" {\n  rules = \"namespace \\\"default\\\" { policy = \\\"write\\\" }\"\n}\n",
	}
}

// renderedDoc is the JSON of stack render after its first line.
func renderedDoc(t *testing.T, out string) renderedStack {
	t.Helper()

	first, rest, _ := strings.Cut(out, "\n")
	if first != renderedNote {
		t.Fatalf("the first line is %q, want %q", first, renderedNote)
	}

	var doc renderedStack
	if err := json.Unmarshal([]byte(rest), &doc); err != nil {
		t.Fatalf("the output after the first line: %v\n%s", err, rest)
	}

	return doc
}

// rigger stack render shows what a region gets: every release, the fleet
// part's included, with the values of the region, and no cluster is asked.
func TestStackRender_Region(t *testing.T) {
	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())
	t.Setenv("NORCA_ADDR", "http://127.0.0.1:1")

	root := writeTree(t, fleetFiles())
	dir := filepath.Join(root, "eu")

	doc := renderedDoc(t, riggerRun(t, exitOK, nil, "stack", cmdRender, dir, "--region", "eu"))

	if doc.Stack != "eu" || doc.Region != "eu" {
		t.Errorf("rendered the stack %s in %s, want eu in eu", doc.Stack, doc.Region)
	}

	byName := map[string]renderedStackRelease{}
	for _, r := range doc.Releases {
		byName[r.Name] = r
	}

	for name, want := range map[string]struct{ part, kind, resource string }{
		"eu":          {kind: "acl-policy", resource: "ops"},
		"fleet":       {part: "fleet", kind: "acl-policy", resource: "reader"},
		"fleet-store": {part: "fleet", kind: "variable", resource: "store"},
	} {
		r, ok := byName[name]
		if !ok {
			t.Errorf("no release %s: %+v", name, doc.Releases)

			continue
		}

		if r.Part != want.part || !r.Enabled || len(r.Resources) != 1 ||
			string(r.Resources[0].Kind) != want.kind || r.Resources[0].Name != want.resource {
			t.Errorf("the release %s = %+v, want the %s %s of the part %q", name, r, want.kind, want.resource, want.part)
		}
	}

	if got := storeSize(t, doc); got != "3" {
		t.Errorf("the store of eu has the size %q, want 3 of regions/eu.vars.hcl of the fleet", got)
	}

	// Another region, another value of the fleet.
	us := renderedDoc(t, riggerRun(t, exitOK, nil, "stack", cmdRender, dir, "--region", "us"))
	if got := storeSize(t, us); got != "2" {
		t.Errorf("the store of us has the size %q, want 2 of regions/us.vars.hcl of the fleet", got)
	}
}

// storeSize is the item size of the variable store of the release
// fleet-store of a rendered stack.
func storeSize(t *testing.T, doc renderedStack) string {
	t.Helper()

	for _, r := range doc.Releases {
		if r.Name != "fleet-store" || len(r.Resources) != 1 {
			continue
		}

		var spec struct {
			Items map[string]string `json:"items"`
		}

		if err := json.Unmarshal(r.Resources[0].Spec, &spec); err != nil {
			t.Fatal(err)
		}

		return spec.Items["size"]
	}

	t.Fatalf("no release fleet-store with its variable: %+v", doc.Releases)

	return ""
}

// stack render takes a stack in a directory only, and a stack that names
// its region is rendered in it.
func TestStackRender_Refused(t *testing.T) {
	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	riggerRunErr(t, "stack render works on a stack in a directory", "stack", cmdRender, "acme/data")

	files := fleetFiles()
	files["eu/stack.hcl"] = strings.Replace(files["eu/stack.hcl"], "name = \"eu\"", "name   = \"eu\"\n  region = \"eu\"", 1)
	root := writeTree(t, files)

	riggerRunErr(t, "names the region eu", "stack", cmdRender, filepath.Join(root, "eu"), "--region", "us")
	riggerRun(t, exitOK, []string{`"region": "eu"`}, "stack", cmdRender, filepath.Join(root, "eu"))
}
