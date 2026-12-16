// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"strings"
	"testing"
	"testing/fstest"

	rigger "github.com/bacanoo-io/norca/rigger"
)

// partHasNoParts is in the error of a part that takes a part of its own.
const partHasNoParts = "no parts of its own"

// localPartStack is a stack of one part with a local source.
const localPartStack = `rigger {
  name = "site"
}

part "db" {
  source = "./parts/db"
  values = { size = 2 }
}
`

// localPartFiles is the stack s with the part db in parts/db: a stack of a
// local module.
func localPartFiles(stack string) fstest.MapFS {
	files := fstest.MapFS{
		"s/stack.hcl":              {Data: []byte(stack)},
		"s/parts/db/stack.hcl":     {Data: []byte("rigger {\n  name = \"data\"\n}\n\nmodule \"db\" {\n  source = \"./modules/db\"\n  values = { size = var.size, password = \"!generate:pw\" }\n}\n")},
		"s/parts/db/variables.hcl": {Data: []byte("variable \"size\" {\n  default = 1\n}\n")},
		"s/parts/db/outputs.hcl":   {Data: []byte("output \"service\" {\n  value = module.db.service\n}\n")},
		"s/secrets.hcl":            {Data: []byte("secret \"apps/db\" {\n  items = { password = \"!generate:db\" }\n}\n")},
	}

	for name, f := range stackFiles("") {
		if rest, ok := strings.CutPrefix(name, "s/modules/db/"); ok {
			files["s/parts/db/modules/db/"+rest] = f
		}
	}

	return files
}

func TestLocalPart_Loads(t *testing.T) {
	t.Parallel()

	files := localPartFiles(localPartStack)
	e := engine(t)

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if diags := e.ValidateStack(t.Context(), s, nil); diags.HasErrors() {
		t.Fatal(diags)
	}

	before, err := s.Digest()
	if err != nil {
		t.Fatal(err)
	}

	files["s/parts/db/variables.hcl"] = &fstest.MapFile{Data: []byte("variable \"size\" {\n  default = 3\n}\n")}

	s, diags = e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	after, err := s.Digest()
	if err != nil {
		t.Fatal(err)
	}

	if before == after {
		t.Errorf("the digest %s did not change with a file of the part", before)
	}
}

func TestLocalPart_Refused(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, stack, expected string
		edit                  func(fstest.MapFS)
	}{
		{
			name:     "VersionRefused",
			stack:    strings.Replace(localPartStack, "values", "version = \"1.0\"\n  values", 1),
			expected: "Version of a local source",
		},
		{
			name:     "OutsideRootRefused",
			stack:    strings.Replace(localPartStack, "./parts/db", "../../x", 1),
			expected: "Source outside the root",
		},
		{
			name:     "RemoteModuleRefused",
			stack:    localPartStack,
			expected: "a local part takes only modules of its own modules/. Copy the module into modules/ of the part",
			edit: func(files fstest.MapFS) {
				files["s/parts/db/stack.hcl"] = &fstest.MapFile{Data: []byte(
					"rigger {\n  name = \"data\"\n}\n\nmodule \"db\" {\n  source = \"example/postgres\"\n}\n")}
			},
		},
		{
			name:     "PartOfAPartRefused",
			stack:    localPartStack,
			expected: partHasNoParts,
			edit: func(files fstest.MapFS) {
				files["s/parts/db/stack.hcl"] = &fstest.MapFile{Data: []byte(
					"rigger {\n  name = \"data\"\n}\n\npart \"inner\" {\n  source = \"./modules/db\"\n}\n")}
			},
		},
		{
			name:     "RegistryPartOfAPartRefused",
			stack:    localPartStack,
			expected: partHasNoParts,
			edit: func(files fstest.MapFS) {
				files["s/parts/db/stack.hcl"] = &fstest.MapFile{Data: []byte(
					"rigger {\n  name = \"data\"\n}\n\npart \"inner\" {\n  source = \"example/stack\"\n}\n")}
			},
		},
		{
			name:     "GitPartOfAPartRefused",
			stack:    localPartStack,
			expected: partHasNoParts,
			edit: func(files fstest.MapFS) {
				files["s/parts/db/stack.hcl"] = &fstest.MapFile{Data: []byte(
					"rigger {\n  name = \"data\"\n}\n\npart \"inner\" {\n  source = \"github.com/acme/stack\"\n}\n")}
			},
		},
		{
			name:     "ModuleOutsideThePartRefused",
			stack:    localPartStack,
			expected: "is not in modules/ of the stack",
			edit: func(files fstest.MapFS) {
				for name, f := range files {
					if rest, ok := strings.CutPrefix(name, "s/parts/db/modules/db/"); ok {
						files["s/modules/db/"+rest] = f
					}
				}

				files["s/parts/db/stack.hcl"] = &fstest.MapFile{Data: []byte(
					"rigger {\n  name = \"data\"\n}\n\nmodule \"db\" {\n  source = \"../../modules/db\"\n}\n")}
			},
		},
		{
			name:     "ItselfRefused",
			stack:    strings.Replace(localPartStack, "./parts/db", "./", 1),
			expected: partHasNoParts,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			files := localPartFiles(tt.stack)
			if tt.edit != nil {
				tt.edit(files)
			}

			_, diags := engine(t).LoadStack(t.Context(), files, "s")
			if !diags.HasErrors() || !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("LoadStack() = %v, want an error with %q", diags, tt.expected)
			}
		})
	}
}

func TestLocalPart_ModulesCountAgainstLimit(t *testing.T) {
	t.Parallel()

	limits := rigger.DefaultLimits()
	limits.Modules = 1

	e, err := rigger.New(rigger.WithLimits(limits))
	if err != nil {
		t.Fatal(err)
	}

	files := localPartFiles(localPartStack)
	files["s/parts/db/stack.hcl"] = &fstest.MapFile{Data: []byte(
		"rigger {\n  name = \"data\"\n}\n\nmodule \"db\" {\n  source = \"./modules/db\"\n}\n\nmodule \"db2\" {\n  source = \"./modules/db\"\n}\n")}

	if _, diags := e.LoadStack(t.Context(), files, "s"); !strings.Contains(diags.Error(), "Too many modules") {
		t.Errorf("LoadStack() = %v, want Too many modules", diags)
	}
}

func TestLocalPart_Archive(t *testing.T) {
	t.Parallel()

	files := localPartFiles(localPartStack)
	files["s/parts/db/.hidden/x"] = &fstest.MapFile{Data: []byte("never sent")}
	e := engine(t)

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	archive, err := s.Archive()
	if err != nil {
		t.Fatal(err)
	}

	names := archiveNames(t, archive)

	for _, want := range []string{"s/parts/db/stack.hcl", "s/parts/db/modules/db/metadata.hcl"} {
		found := false

		for _, n := range names {
			found = found || n == want
		}

		if !found {
			t.Errorf("the archive %v has no %s", names, want)
		}
	}

	loaded, diags := e.LoadStackFiles(t.Context(), archive)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	want, err := s.Digest()
	if err != nil {
		t.Fatal(err)
	}

	if got, err := loaded.Digest(); err != nil || got != want {
		t.Errorf("loaded digest %s (%v), want %s", got, err, want)
	}

	if diags := e.ValidateStack(t.Context(), loaded, nil); diags.HasErrors() {
		t.Error(diags)
	}
}

// A local part outside the directory of the stack is packed with its
// modules.
func TestLocalPart_ArchiveOutsideTheStack(t *testing.T) {
	t.Parallel()

	files := localPartFiles(strings.Replace(localPartStack, "./parts/db", "../shared/db", 1))
	for name, f := range files {
		if rest, ok := strings.CutPrefix(name, "s/parts/db/"); ok {
			files["shared/db/"+rest] = f

			delete(files, name)
		}
	}

	e := engine(t)

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	archive, err := s.Archive()
	if err != nil {
		t.Fatal(err)
	}

	loaded, diags := e.LoadStackFiles(t.Context(), archive)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if diags := e.ValidateStack(t.Context(), loaded, nil); diags.HasErrors() {
		t.Error(diags)
	}
}

// A stack with a local part is planned in the evaluation child as in this
// process: the child gets the files of the part with the stack.
func TestLocalPart_ChildEvaluation(t *testing.T) {
	t.Parallel()

	files := localPartFiles(localPartStack)

	here := planOf(t, stackEngine(t, newFakeCluster()), files, nil)
	child := planOf(t, childEngine(t, newFakeCluster(), nil), files, nil)

	if actions(child) != "db-db:install" || actions(child) != actions(here) {
		t.Errorf("plan in the child = %s, in this process = %s, want db installed", actions(child), actions(here))
	}
}

// A local part has no lock entry and is not fetched: the engine fetches
// nothing for the stack and the bundle lists nothing for it.
func TestLocalPart_NoLockNoFetch(t *testing.T) {
	t.Parallel()

	e := engine(t) // no fetcher: a fetch would fail

	files := localPartFiles(localPartStack)

	s, lock, diags := e.SyncStack(t.Context(), files, "s", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if strings.Contains(string(lock), `stack "`) {
		t.Errorf("the lock file has an entry for a local part:\n%s", lock)
	}

	if got := s.SourcedModules(); len(got) != 0 {
		t.Errorf("SourcedModules() = %v, want none", got)
	}

	if got := s.Unbundled(); len(got) != 0 {
		t.Errorf("Unbundled() = %v, want none", got)
	}
}

// The file of a region of a part is checked alone, as one of the stack: the
// values the stack gives the part do not hide a value of the wrong type,
// and the error names the part and the file.
func TestLocalPart_RegionFileChecked(t *testing.T) {
	t.Parallel()

	files := localPartFiles(localPartStack)
	files["s/parts/db/variables.hcl"] = &fstest.MapFile{Data: []byte("variable \"size\" {\n  type    = number\n  default = 1\n}\n")}
	files["s/parts/db/regions/eu.vars.hcl"] = &fstest.MapFile{Data: []byte("size = \"big\"\n")}

	e := engine(t)

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	diags = e.ValidateStack(t.Context(), s, nil)

	all := make([]string, 0, len(diags))
	for _, d := range diags {
		all = append(all, d.Error())
	}

	for _, want := range []string{"parts/db/regions/eu.vars.hcl", `part "db"`, "var.size"} {
		if !strings.Contains(strings.Join(all, "\n"), want) {
			t.Errorf("ValidateStack = %q, want an error that names %s", all, want)
		}
	}
}
