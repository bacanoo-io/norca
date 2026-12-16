// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/source"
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
			name:  "RemoteModuleNotLockedRefused",
			stack: localPartStack,
			expected: `In the part "db": example/postgres has no entry in ./parts/db/rigger.lock.hcl, the lock file of the part; ` +
				"run rigger stack sync in the part's directory (./parts/db), or copy a local module into its modules/.",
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

// The layout of a fleet: the region stack r/eu takes the stack fleet, two
// directories up, as a local part. The fleet takes api of the registry
// acme, pinned by its own lock file.
const (
	regionDir  = "r/eu"
	fleetDir   = "fleet"
	fleetLock  = fleetDir + "/rigger.lock.hcl"
	fleetAPI   = "fleet-api"
	regionPart = "rigger {\n  name = \"eu\"\n}\n\npart \"fleet\" {\n  source = \"../../fleet\"\n}\n"
)

// fleetFiles are the region stack region and the fleet, not synced.
func fleetFiles(region string) fstest.MapFS {
	fleet := strings.Replace(acmeRegistry, `name = "site"`, `name = "fleet"`, 1) +
		"\nmodule \"api\" {\n  source  = \"" + apiSource + "\"\n  version = \"~> 1.0\"\n}\n"

	return fstest.MapFS{
		regionDir + "/stack.hcl": {Data: []byte(region)},
		fleetDir + "/stack.hcl":  {Data: []byte(fleet)},
	}
}

// syncedFleet is files with the lock file of the fleet a sync in its
// directory writes.
func syncedFleet(t *testing.T, e *rigger.Engine, files fstest.MapFS) fstest.MapFS {
	t.Helper()

	_, lock, diags := e.SyncStack(t.Context(), files, fleetDir, false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	files[fleetLock] = &fstest.MapFile{Data: lock}

	return files
}

// acmeHost are the rules of a host that has acme as a registry and holds
// the key k of api.
func acmeHost(k testKey) func(req source.Request) (rigger.SourceTrust, error) {
	return func(req source.Request) (rigger.SourceTrust, error) {
		if req.Source != apiSource {
			return rigger.SourceTrust{}, nil
		}

		return rigger.SourceTrust{TrustedKeys: [][]string{{k.pem}}, Registry: true}, nil
	}
}

// A local part locks its own modules of registries: a sync in its directory
// writes its lock file, a sync of the stack that takes it does not repeat
// them, and the package of the stack carries them of their own kind,
// signed, under a trust of the stack that requires a signature.
func TestLocalPart_LocksItsOwnModules(t *testing.T) {
	t.Parallel()

	k := newTestKey(t)

	for _, tt := range []struct {
		name   string
		region string
	}{
		{name: "no trust", region: regionPart},
		{name: "a trust that requires a signature", region: trusting(regionPart, k, true)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := newSyncEngine(t, apiTree(t, k))
			files := syncedFleet(t, e, fleetFiles(tt.region))

			if !strings.Contains(string(files[fleetLock].Data), apiSource) {
				t.Fatalf("the lock file of the fleet has no %s:\n%s", apiSource, files[fleetLock].Data)
			}

			_, lock, diags := e.SyncStack(t.Context(), files, regionDir, false)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if strings.Contains(string(lock), apiSource) {
				t.Errorf("the lock file of the region repeats a module of the fleet:\n%s", lock)
			}

			pkg, diags := e.Package(t.Context(), files, regionDir)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			// The CLI packs the stack it loaded; the deployer packs the
			// directory: the same bytes.
			s, diags := e.LoadStack(t.Context(), files, regionDir)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			loaded, diags := s.Package()
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if !bytes.Equal(loaded.Archive, pkg.Archive) {
				t.Error("the package of the loaded stack is not the package of its directory")
			}

			if !slices.ContainsFunc(s.SourcedModules(), func(m rigger.SourcedModule) bool { return m.Source == apiSource }) {
				t.Errorf("SourcedModules() = %v, want %s of the fleet", s.SourcedModules(), apiSource)
			}

			host, err := loadOnHost(t, pkg.Archive, acmeHost(k))
			if err != nil {
				t.Fatal(err)
			}

			want := []rigger.CheckedSource{
				{Release: fleetAPI, Part: "fleet", Kind: rigger.SourceRegistry, Source: apiSource, Version: publishedVersion, Signed: true},
			}
			if got := host.CheckedSources(); !reflect.DeepEqual(got, want) {
				t.Errorf("CheckedSources() = %+v, want %+v", got, want)
			}
		})
	}
}

// The modules of a local part are refused without the lock file of the
// part, with one whose digest was changed, and under a trust of the stack
// whose key does not sign them.
func TestLocalPart_LockRefused(t *testing.T) {
	t.Parallel()

	k, other := newTestKey(t), newTestKey(t)
	tree := apiTree(t, k)

	notLocked := `In the part "fleet": acme/api has no entry in ../../fleet/rigger.lock.hcl, the lock file of the part; ` +
		"run rigger stack sync in the part's directory (../../fleet), or copy a local module into its modules/."

	t.Run("not locked", func(t *testing.T) {
		t.Parallel()

		e := newSyncEngine(t, tree)
		files := fleetFiles(regionPart)

		if _, diags := e.LoadStack(t.Context(), files, regionDir); !strings.Contains(diags.Error(), notLocked) {
			t.Errorf("LoadStack() = %v, want %q", diags, notLocked)
		}

		if _, _, diags := e.SyncStack(t.Context(), files, regionDir, false); !strings.Contains(diags.Error(), notLocked) {
			t.Errorf("SyncStack() = %v, want %q", diags, notLocked)
		}

		if _, diags := e.Package(t.Context(), files, regionDir); !strings.Contains(diags.Error(), notLocked) {
			t.Errorf("Package() = %v, want %q", diags, notLocked)
		}
	})

	t.Run("a digest changed in the package", func(t *testing.T) {
		t.Parallel()

		e := newSyncEngine(t, tree)
		files := syncedFleet(t, e, fleetFiles(regionPart))
		lock := string(files[fleetLock].Data)

		_, after, ok := strings.Cut(lock, `digest`)
		if !ok {
			t.Fatalf("the lock file has no digest:\n%s", lock)
		}

		_, after, _ = strings.Cut(after, `"`)
		digest, _, _ := strings.Cut(after, `"`)
		tampered := strings.Replace(lock, digest, "sha256:"+strings.Repeat("0", 64), 1)

		pkg, diags := e.Package(t.Context(), files, regionDir)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		archive := withFile(t, readPackage(t, pkg.Archive), fleetLock, []byte(tampered))

		_, err := loadOnHost(t, archive, acmeHost(k))
		if err == nil || !strings.Contains(err.Error(), `In the part "fleet"`) || !strings.Contains(err.Error(), "the lock file records") {
			t.Errorf("LoadPackage() = %v, want the digest of the lock file of the part refused", err)
		}
	})

	t.Run("a trust of the stack of another key", func(t *testing.T) {
		t.Parallel()

		e := newSyncEngine(t, tree)
		files := syncedFleet(t, e, fleetFiles(trusting(regionPart, other, true)))

		want := `In the part "fleet": acme/api 1.0.0: ` + rigger.ErrNotTrusted.Error()
		if _, diags := e.LoadStack(t.Context(), files, regionDir); !strings.Contains(diags.Error(), want) {
			t.Errorf("LoadStack() = %v, want %q", diags, want)
		}
	})
}

// A stack whose local part has a module of a registry is planned in the
// evaluation child as in this process: the child gets the module with the
// files of the part.
func TestLocalPart_ChildEvaluationOfItsModules(t *testing.T) {
	t.Parallel()

	k := newTestKey(t)
	tree := apiTree(t, k)
	files := syncedFleet(t, newSyncEngine(t, tree), fleetFiles(regionPart))
	fetcher := rigger.WithFetcher(repoFetcher{tree: tree, version: publishedVersion})

	planIn := func(e *rigger.Engine) string {
		s, diags := e.LoadStack(t.Context(), files, regionDir)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		plan, diags := e.PlanStack(t.Context(), s, nil)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		return actions(plan)
	}

	here, child := planIn(newSyncEngine(t, tree)), planIn(childEngine(t, newFakeCluster(), nil, fetcher))
	if !strings.Contains(here, fleetAPI) || child != here {
		t.Errorf("plan in the child = %s, in this process = %s, want %s in both", child, here, fleetAPI)
	}
}

// Vendoring a stack writes the modules of sources of its local part into
// modules/vendor/ of the part and leaves out the lock file of the part: the
// vendored stack loads without a fetcher.
func TestLocalPart_Vendored(t *testing.T) {
	t.Parallel()

	k := newTestKey(t)
	e := newSyncEngine(t, apiTree(t, k))

	files := fstest.MapFS{}

	for name, f := range fleetFiles(strings.Replace(regionPart, "../../fleet", "./parts/fleet", 1)) {
		name = strings.Replace(name, regionDir+"/", "s/", 1)
		files[strings.Replace(name, fleetDir+"/", "s/parts/fleet/", 1)] = f
	}

	_, lock, diags := e.SyncStack(t.Context(), files, "s/parts/fleet", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	files["s/parts/fleet/rigger.lock.hcl"] = &fstest.MapFile{Data: lock}

	v, diags := e.VendorStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if _, ok := v.Files["parts/fleet/rigger.lock.hcl"]; ok {
		t.Error("the vendored stack has the lock file of the part")
	}

	if len(v.Vendored) != 1 || v.Vendored[0].Release != fleetAPI || !strings.HasPrefix(v.Vendored[0].Dir, "./modules/vendor/") {
		t.Errorf("Vendored = %+v, want %s in ./modules/vendor/ of the part", v.Vendored, fleetAPI)
	}

	vendored := fstest.MapFS{}
	for name, data := range v.Files {
		vendored["v/"+name] = &fstest.MapFile{Data: data}
	}

	if _, diags := engine(t).LoadStack(t.Context(), vendored, "v"); diags.HasErrors() {
		t.Errorf("the vendored stack does not load without a fetcher: %v", diags)
	}
}

// The trust of the stack goes over a module of a registry of its local part
// by the repository of the registry, not by the name the part gives it.
func TestLocalPart_OuterTrustByRepository(t *testing.T) {
	t.Parallel()

	k, other := newTestKey(t), newTestKey(t)
	tree := apiTree(t, k)

	// region is the region stack with the registry name of repo and the
	// trust blocks trust.
	region := func(name, repo, trust string) string {
		return "rigger {\n  name = \"eu\"\n\n  registry \"" + name + "\" {\n    source = \"" + repo + "\"\n  }\n\n" + trust + "}\n\n" +
			"part \"fleet\" {\n  source = \"../../fleet\"\n}\n"
	}
	keyed := func(key testKey) string { return "    public_keys = [<<EOT\n" + key.pem + "EOT\n    ]\n" }
	rule := func(registry string, require bool, key testKey) string {
		block := "  trust {\n"
		if registry != "" {
			block += "    registry = \"" + registry + "\"\n"
		}

		if require {
			block += "    require_signature = true\n"
		}

		return block + keyed(key) + "  }\n\n"
	}

	refused := `In the part "fleet": acme/api 1.0.0: ` + rigger.ErrNotTrusted.Error()

	for _, tt := range []struct {
		name, region string
		refused      bool
	}{
		{
			// The part calls its repository acme: the rule of acme of the
			// stack, of another repository, takes no part; its default rule does.
			name:    "a rule of another repository of the same name does not take it",
			region:  region("acme", "github.com/other/rigger", rule("acme", false, k)+rule("", true, other)),
			refused: true,
		},
		{
			name:   "a rule of another repository of the same name does not refuse it",
			region: region("acme", "github.com/other/rigger", rule("acme", true, other)),
		},
		{
			name:    "the rule of the same repository under another name refuses it",
			region:  region("corp", "https://github.com/acme/rigger/", rule("corp", true, other)),
			refused: true,
		},
		{
			name:   "the rule of the same repository under another name takes it",
			region: region("corp", "https://github.com/acme/rigger/", rule("corp", true, k)+rule("", true, other)),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := newSyncEngine(t, tree)
			files := syncedFleet(t, e, fleetFiles(tt.region))

			_, diags := e.LoadStack(t.Context(), files, regionDir)

			switch {
			case tt.refused && !strings.Contains(diags.Error(), refused):
				t.Errorf("LoadStack() = %v, want %q", diags, refused)
			case !tt.refused && diags.HasErrors():
				t.Errorf("LoadStack() = %v, want it loaded", diags)
			}
		})
	}
}
