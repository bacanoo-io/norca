// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
