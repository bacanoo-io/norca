// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/sign"
	"github.com/bacanoo-io/norca/rigger/source"
)

// dataSlug is the directory of the published stack acme/data 1.0.0 in a
// package.
const dataSlug = "acme_data_1.0.0"

// signStack signs the published stack in dir of tree, named name, with a
// fresh key, and returns the signature as the manifest records it.
func signStack(t *testing.T, tree fstest.MapFS, dir, name string) string {
	t.Helper()

	s, diags := engine(t).ReadStack(t.Context(), tree, dir)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	digest, err := s.Digest()
	if err != nil {
		t.Fatal(err)
	}

	key, err := sign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	id, err := sign.KeyID(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	sig, err := sign.Sign(key, digest, name, publishedVersion)
	if err != nil {
		t.Fatal(err)
	}

	data, err := json.Marshal(sig)
	if err != nil {
		t.Fatal(err)
	}

	tree[path.Join(dir, sign.SignatureDir, sign.FileName(id))] = &fstest.MapFile{Data: data}

	return string(data)
}

// under is the files of the entries under dir, named from it.
func under(entries []archiveEntry, dir string) fstest.MapFS {
	out := fstest.MapFS{}

	for _, e := range entries {
		if rel, ok := strings.CutPrefix(e.header.Name, dir+"/"); ok {
			out[rel] = &fstest.MapFile{Data: e.data}
		}
	}

	return out
}

// packageSource is the source of the release named release of m.
func packageSource(t *testing.T, m rigger.PackageManifest, release string) rigger.PackageSource {
	t.Helper()

	i := slices.IndexFunc(m.Sources, func(ps rigger.PackageSource) bool { return ps.Release == release })
	if i < 0 {
		t.Fatalf("the manifest has no source of the release %s: %+v", release, m.Sources)
	}

	return m.Sources[i]
}

// checkVerbatim checks that copied holds the files under dir of tree, but
// the hidden ones, byte for byte, and nothing else.
func checkVerbatim(t *testing.T, tree, copied fstest.MapFS, dir string) {
	t.Helper()

	var fetched []string

	for name, f := range tree {
		if !strings.HasPrefix(name, dir+"/") || strings.Contains(name, "/.") {
			continue
		}

		fetched = append(fetched, name)

		if c, ok := copied[name]; !ok || !bytes.Equal(c.Data, f.Data) {
			t.Errorf("the package does not have %s as it was fetched", name)
		}
	}

	slices.Sort(fetched)

	if got := slices.Sorted(maps.Keys(copied)); !slices.Equal(got, fetched) {
		t.Errorf("the files in the package = %v, want %v", got, fetched)
	}
}

// A published part is packed as it was fetched: its files byte for byte,
// its lock file and its stack.hcl as written, so that the digest of the
// copy is the one the manifest records and its signature signs.
func TestPackage_PartVerbatim(t *testing.T) {
	t.Parallel()

	tree := dataWithWeb(t)
	sig := signStack(t, tree, "stacks/data", "data")

	e := newSyncEngine(t, tree)
	p := packed(t, e, syncedFiles(t, e, stackFiles(siteStack)))
	entries := readPackage(t, p.Archive)

	part := packageSource(t, p.Manifest, "data")
	if want := packedParts + dataSlug; part.Dir != want || part.Kind != rigger.SourcePublished || !slices.Equal(part.Signatures, []string{sig}) {
		t.Errorf("the source of the part = %+v, want the directory %s, the kind %s and its signature", part, want, rigger.SourcePublished)
	}

	copied := under(entries, part.Dir)
	checkVerbatim(t, tree, copied, "stacks/data")

	if _, ok := copied["stacks/data/rigger.lock.hcl"]; !ok {
		t.Error("the package has no lock file of the part")
	}

	s, diags := engine(t).ReadStack(t.Context(), copied, "stacks/data")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if digest, err := s.Digest(); err != nil || digest != part.Digest {
		t.Errorf("the digest of the copy of the part = %s (%v), the manifest records %s", digest, err, part.Digest)
	}

	// The module of a source of the part is packed as fetched too.
	web := packageSource(t, p.Manifest, "data-web")
	if want := packedModules + webSlug; web.Dir != want {
		t.Errorf("the module web of the part is in %s, want %s", web.Dir, want)
	}

	digest, err := engine(t).ModuleDigest(t.Context(), under(entries, web.Dir), "modules/web")
	if err != nil || digest != web.Digest {
		t.Errorf("the digest of the copy of web = %s (%v), the manifest records %s", digest, err, web.Digest)
	}
}

// failingFetcher fails the test it is of on every call: a package loads
// without fetching anything.
type failingFetcher struct{ t *testing.T }

func (f failingFetcher) Versions(_ context.Context, req source.Request) ([]source.Available, error) {
	f.t.Errorf("the versions of %s are asked for", req.Source)

	return nil, errors.New("no versions here")
}

func (f failingFetcher) Fetch(_ context.Context, req source.Request) (source.Fetched, error) {
	f.t.Errorf("%s %s is fetched", req.Source, req.Version)

	return source.Fetched{}, errors.New("nothing to fetch here")
}

// mixedStack has modules of git, of a registry (signed) and local, and a
// published part with a module of git of its own.
const mixedStack = threeStack + `
part "data" {
  source  = "acme/data"
  version = "~> 1.0"
  values  = { size = 2 }
}
`

// A package loads its sources from its own files: after the stack's
// directory is applied, the plan of the loaded package, by an engine whose
// fetcher fails the test, is the plan of the directory, and changes
// nothing. (Before, the passwords the stack generates differ per plan.)
func TestLoadStackFiles_PackageFetcher(t *testing.T) {
	t.Parallel()

	tree := dataWithWeb(t)
	signed, _ := threeTree(t)
	maps.Copy(tree, signed)

	e := newSyncEngine(t, tree)
	files := syncedFiles(t, e, stackFiles(mixedStack))
	p := packed(t, e, files)

	f := newFakeCluster()

	fromDir, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(repoFetcher{tree: tree, version: publishedVersion}))
	if err != nil {
		t.Fatal(err)
	}

	fromPackage, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(failingFetcher{t: t}))
	if err != nil {
		t.Fatal(err)
	}

	plan := func(e *rigger.Engine, load func() (*rigger.Stack, error)) *rigger.StackPlan {
		t.Helper()

		s, err := load()
		if err != nil {
			t.Fatal(err)
		}

		plan, diags := e.PlanStack(t.Context(), s, nil)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		return plan
	}

	loadDir := func() (*rigger.Stack, error) {
		s, diags := fromDir.LoadStack(t.Context(), files, "s")
		if diags.HasErrors() {
			return nil, diags
		}

		return s, nil
	}

	loadPackage := func() (*rigger.Stack, error) {
		s, diags := fromPackage.LoadStackFiles(t.Context(), p.Archive)
		if diags.HasErrors() {
			return nil, diags
		}

		return s, nil
	}

	if _, diags := fromDir.ApplyStack(t.Context(), plan(fromDir, loadDir), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	again := plan(fromPackage, loadPackage)
	if got, want := plannedOf(again), plannedOf(plan(fromDir, loadDir)); !reflect.DeepEqual(got, want) {
		t.Errorf("the plan of the package:\n%+v\nof the directory:\n%+v", got, want)
	}

	if len(again.Releases) != 5 {
		t.Errorf("the package plans %d releases, want 5 (web, api, db, data-db, data-web)", len(again.Releases))
	}

	for _, r := range again.Releases {
		if r.Action != rigger.ActionUnchanged {
			t.Errorf("the release %s of the stack applied is planned as %s, want unchanged", r.Release.Name, r.Action)
		}
	}
}

// A source the manifest of a package does not list is not fetched from
// anywhere: the package does not load.
func TestLoadStackFiles_SourceNotInPackage(t *testing.T) {
	t.Parallel()

	tree, _ := threeTree(t)
	e := newSyncEngine(t, tree)
	p := packed(t, e, syncedFiles(t, e, stackFiles(threeStack)))

	m := p.Manifest
	m.Sources = slices.DeleteFunc(slices.Clone(m.Sources), func(ps rigger.PackageSource) bool { return ps.Source == webSource })

	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	_, diags := engine(t).LoadStackFiles(t.Context(), repack(t, readPackage(t, p.Archive), string(data)))
	if want := webSource + " 1.0.0 is not in the package"; !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
		t.Errorf("diagnostics = %v, want %q", diags, want)
	}
}

// tampered is the package of threeStack with its manifest changed by
// change, as a client could send it.
func tampered(t *testing.T, change func(m *rigger.PackageManifest)) []byte {
	t.Helper()

	tree, _ := threeTree(t)
	e := newSyncEngine(t, tree)
	p := packed(t, e, syncedFiles(t, e, stackFiles(threeStack)))

	m := p.Manifest
	m.Sources = slices.Clone(m.Sources)
	change(&m)

	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return repack(t, readPackage(t, p.Archive), string(data))
}

// setSource changes the source of the named release of m.
func setSource(m *rigger.PackageManifest, release string, change func(ps *rigger.PackageSource)) {
	for i := range m.Sources {
		if m.Sources[i].Release == release {
			change(&m.Sources[i])
		}
	}
}

// The manifest of a package says what the servers trust of its sources:
// what it says of a source is checked against the source's address when
// the package loads.
func TestLoadStackFiles_ManifestOfTheAddresses(t *testing.T) {
	t.Parallel()

	webDir := packedModules + webSlug

	tests := []struct {
		name     string
		change   func(m *rigger.PackageManifest)
		expected string
	}{
		{
			name: "a git module said to be of a registry",
			change: func(m *rigger.PackageManifest) {
				setSource(m, webName, func(ps *rigger.PackageSource) { ps.Kind = rigger.SourceRegistry })
			},
			expected: webSource + " 1.0.0 is of the kind git by its address, not registry",
		},
		{
			name: "a module of a registry said to be local",
			change: func(m *rigger.PackageManifest) {
				setSource(m, "api", func(ps *rigger.PackageSource) { ps.Kind = rigger.SourceLocal })
			},
			expected: apiSource + " 1.0.0 is of the kind registry by its address, not local",
		},
		{
			name: "a local module said to be of git",
			change: func(m *rigger.PackageManifest) {
				setSource(m, "db", func(ps *rigger.PackageSource) { ps.Kind = rigger.SourceGit })
			},
			expected: "./modules/db 1.0.0 is of the kind local by its address, not git",
		},
		{
			name: "a module in the directory of another",
			change: func(m *rigger.PackageManifest) {
				setSource(m, webName, func(ps *rigger.PackageSource) { ps.Dir = packedModules + apiSlug })
			},
			expected: `the directory of ` + webSource + ` 1.0.0 in the package is "` + webDir + `" by its address, not "` + packedModules + apiSlug + `"`,
		},
		{
			name: "a directory outside the package",
			change: func(m *rigger.PackageManifest) {
				setSource(m, webName, func(ps *rigger.PackageSource) { ps.Dir = "../web" })
			},
			expected: `not "../web"`,
		},
		{
			name:     "a source without its directory",
			change:   func(m *rigger.PackageManifest) { setSource(m, webName, func(ps *rigger.PackageSource) { ps.Dir = "" }) },
			expected: `in the package is "` + webDir + `" by its address, not ""`,
		},
		{
			name: "a local module with a directory",
			change: func(m *rigger.PackageManifest) {
				setSource(m, "db", func(ps *rigger.PackageSource) { ps.Dir = "modules/db" })
			},
			expected: `the directory of ./modules/db 1.0.0 in the package is "" by its address, not "modules/db"`,
		},
		{
			name: "a source twice, of two contents",
			change: func(m *rigger.PackageManifest) {
				web := m.Sources[slices.IndexFunc(m.Sources, func(ps rigger.PackageSource) bool { return ps.Release == webName })]
				web.Release, web.Digest = "other", "sha256:"+strings.Repeat("0", 64)
				m.Sources = append(m.Sources, web)
			},
			expected: webSource + " 1.0.0 is there twice, of two contents; a package holds one",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := engine(t).LoadStackFiles(t.Context(), tampered(t, tt.change))
			if !diags.HasErrors() || !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %v, want %q", diags, tt.expected)
			}
		})
	}

	// A source of one content may be there for several releases, but only
	// for releases the stack has: the manifest is matched with the stack
	// release by release.
	t.Run("a source twice, of one content, for a release the stack does not have", func(t *testing.T) {
		t.Parallel()

		archive := tampered(t, func(m *rigger.PackageManifest) {
			web := m.Sources[slices.IndexFunc(m.Sources, func(ps rigger.PackageSource) bool { return ps.Release == webName })]
			web.Release = "other"
			m.Sources = append(m.Sources, web)
		})

		want := rigger.PackageManifestFile + " records " + webSource + " 1.0.0 for the release other, which the stack does not have"
		if _, diags := engine(t).LoadStackFiles(t.Context(), archive); !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
			t.Errorf("diagnostics = %v, want %q", diags, want)
		}
	})
}

// A package of as many files as a stack may have loads: the manifests of
// the archive are no files of the stack. The stack lies in a/ and its
// module in m/ of the package, so every file comes before the manifest
// rigger.package.json in the archive.
func TestPackage_FileLimit(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"a/stack.hcl":       {Data: []byte("rigger {\n  name = \"many\"\n}\n\nmodule \"m\" {\n  source = \"../m\"\n}\n")},
		"m/" + metadataFile: {Data: []byte(emptyModule)},
	}

	for i := len(files); i < rigger.MaxStackFiles; i++ {
		files[fmt.Sprintf("a/files/f%04d.txt", i)] = &fstest.MapFile{Data: []byte("x\n")}
	}

	e := engine(t)

	p, diags := e.Package(t.Context(), files, "a")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	names := entryNames(readPackage(t, p.Archive))
	if len(names) != rigger.MaxStackFiles+2 || names[len(names)-1] != rigger.PackageManifestFile {
		t.Fatalf("the archive has %d entries, the last %s; want %d files and the two manifests, the package manifest last",
			len(names), names[len(names)-1], rigger.MaxStackFiles)
	}

	if _, diags := e.LoadStackFiles(t.Context(), p.Archive); diags.HasErrors() {
		t.Errorf("a package of %d files does not load: %v", rigger.MaxStackFiles, diags)
	}

	files["a/files/one-more.txt"] = &fstest.MapFile{Data: []byte("x\n")}

	want := fmt.Sprintf("the files are more than %d, over the limit; the largest files: ", rigger.MaxStackFiles)
	if _, diags := e.Package(t.Context(), files, "a"); !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
		t.Errorf("a package of %d files: %v, want %q", rigger.MaxStackFiles+1, diags, want)
	}
}

// A stack and a local part of it may each have a local module of the same
// path and version, of other files: they are files of the package, not one
// source, so the package packs and loads.
func TestPackage_LocalPathsOfTwoStacks(t *testing.T) {
	t.Parallel()

	const appMetadata = "module {\n  name    = \"app\"\n  version = \"0.1.0\"\n}\n"

	files := fstest.MapFS{
		"s/stack.hcl": {Data: []byte("rigger {\n  name = \"s\"\n}\n\nmodule \"app\" {\n  source = \"./modules/app\"\n}\n\n" +
			"part \"p\" {\n  source = \"./parts/p\"\n}\n")},
		"s/modules/app/" + metadataFile:         {Data: []byte(appMetadata)},
		"s/parts/p/stack.hcl":                   {Data: []byte("rigger {\n  name = \"p\"\n}\n\nmodule \"app\" {\n  source = \"./modules/app\"\n}\n")},
		"s/parts/p/modules/app/" + metadataFile: {Data: []byte(appMetadata)},
		"s/parts/p/modules/app/variables.hcl":   {Data: []byte("variable \"size\" {\n  default = 1\n}\n")},
	}

	e := engine(t)
	p := packed(t, e, files)

	app, partApp := packageSource(t, p.Manifest, "app"), packageSource(t, p.Manifest, "p-app")
	if app.Source != partApp.Source || app.Version != partApp.Version || app.Digest == partApp.Digest {
		t.Fatalf("the modules app = %+v and %+v, want one source and version of two digests", app, partApp)
	}

	if _, diags := e.LoadStackFiles(t.Context(), p.Archive); diags.HasErrors() {
		t.Errorf("the package does not load: %v", diags)
	}
}

// signedCommit is the commit at which commitFetcher has web signed.
const signedCommit = "fedcba9876543210fedcba9876543210fedcba98"

// commitFetcher fetches one version of each source, from signed at
// signedCommit, which it names as the newest, and from plain at any other
// commit: web is signed at one and not at the other, of one content.
type commitFetcher struct{ plain, signed fstest.MapFS }

func (f commitFetcher) Versions(_ context.Context, req source.Request) ([]source.Available, error) {
	return []source.Available{{Version: publishedVersion, Ref: req.TagPrefix + publishedVersion, Commit: signedCommit}}, nil
}

func (f commitFetcher) Fetch(_ context.Context, req source.Request) (source.Fetched, error) {
	tree, commit := f.plain, partCommit
	if req.Commit == signedCommit {
		tree, commit = f.signed, signedCommit
	}

	return source.Fetched{
		FS: tree, Dir: req.Path,
		Origin: source.Origin{Source: req.Source, Version: req.Version, Ref: req.TagPrefix + req.Version, Commit: commit},
	}, nil
}

// One source and version of one digest that two stacks fetched with other
// signatures is refused by packing, as the loader refuses its manifest:
// the package holds one copy of a source.
func TestPackage_SignaturesOfTwoContents(t *testing.T) {
	t.Parallel()

	plain := dataWithWeb(t)
	signed := maps.Clone(plain)
	signModule(t, signed, "modules/web", webName)

	e, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithFetcher(commitFetcher{plain: plain, signed: signed}))
	if err != nil {
		t.Fatal(err)
	}

	// The stack takes web at signedCommit, its part data at partCommit
	// (the lock file of data).
	stack := siteStack + "\nmodule \"web\" {\n  source  = \"" + webSource + "\"\n  version = \"~> 1.0\"\n}\n"

	_, diags := e.Package(t.Context(), syncedFiles(t, e, stackFiles(stack)), "s")
	if want := webSource + " 1.0.0 is there twice, of two contents; a package holds one"; !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
		t.Errorf("diagnostics = %v, want %q", diags, want)
	}
}

// signModule signs the module in dir of tree, named name, with a fresh key.
func signModule(t *testing.T, tree fstest.MapFS, dir, name string) {
	t.Helper()

	digest, err := engine(t).ModuleDigest(t.Context(), tree, dir)
	if err != nil {
		t.Fatal(err)
	}

	key, err := sign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	id, err := sign.KeyID(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	sig, err := sign.Sign(key, digest, name, publishedVersion)
	if err != nil {
		t.Fatal(err)
	}

	data, err := json.Marshal(sig)
	if err != nil {
		t.Fatal(err)
	}

	tree[path.Join(dir, sign.SignatureDir, sign.FileName(id))] = &fstest.MapFile{Data: data}
}
