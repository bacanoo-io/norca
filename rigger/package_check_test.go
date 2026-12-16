// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"context"
	"crypto/ecdsa"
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

// zeroDigest is a digest no content has.
const zeroDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// Names of the stacks of the tests.
const (
	apiRelease    = "api"
	dbSource      = "./modules/db"
	dataPart      = "data"
	dataDBRelease = "data-db"
	// dataSource is the address of the published stack data.
	dataSource = "acme/data"
)

// testKey is a signing key and the PEM of its public key.
type testKey struct {
	key *ecdsa.PrivateKey
	pem string
}

func newTestKey(t *testing.T) testKey {
	t.Helper()

	key, err := sign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	pub, err := sign.MarshalPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	return testKey{key: key, pem: string(pub)}
}

// sign writes a signature of k of the digest of name into the signature
// directory of dir of tree.
func (k testKey) sign(t *testing.T, tree fstest.MapFS, dir, digest, name string) {
	t.Helper()

	id, err := sign.KeyID(&k.key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	sig, err := sign.Sign(k.key, digest, name, publishedVersion)
	if err != nil {
		t.Fatal(err)
	}

	data, err := json.Marshal(sig)
	if err != nil {
		t.Fatal(err)
	}

	tree[path.Join(dir, sign.SignatureDir, sign.FileName(id))] = &fstest.MapFile{Data: data}
}

// signModule signs the module in dir of tree, named name, with k.
func (k testKey) signModule(t *testing.T, tree fstest.MapFS, dir, name string) {
	t.Helper()

	digest, err := engine(t).ModuleDigest(t.Context(), tree, dir)
	if err != nil {
		t.Fatal(err)
	}

	k.sign(t, tree, dir, digest, name)
}

// signStack signs the published stack in dir of tree, named name, with
// k.
func (k testKey) signStack(t *testing.T, tree fstest.MapFS, dir, name string) {
	t.Helper()

	s, diags := engine(t).ReadStack(t.Context(), tree, dir)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	digest, err := s.Digest()
	if err != nil {
		t.Fatal(err)
	}

	k.sign(t, tree, dir, digest, name)
}

// trusting is the stack with a trust block of the key k: required or not.
func trusting(stack string, k testKey, require bool) string {
	block := "  trust {\n"
	if require {
		block += "    require_signature = true\n"
	}

	block += "    public_keys = [<<EOT\n" + k.pem + "EOT\n    ]\n  }\n\n"

	return strings.Replace(stack, "rigger {\n", "rigger {\n"+block, 1)
}

// apiTree is the repository of web and api, api signed by k.
func apiTree(t *testing.T, k testKey) fstest.MapFS {
	t.Helper()

	tree := webTree()
	tree["modules/api/"+metadataFile] = &fstest.MapFile{Data: []byte(apiMetadata)}
	k.signModule(t, tree, "modules/api", apiRelease)

	return tree
}

// withFile is the entries of a package with the file name replaced by data.
func withFile(t *testing.T, entries []archiveEntry, name string, data []byte) []byte {
	t.Helper()

	return rewritten(t, entries, name, data, func(*rigger.PackageManifest) {})
}

// rewritten is the entries of a package with the file name replaced by
// data and the manifest changed by change.
func rewritten(t *testing.T, entries []archiveEntry, name string, data []byte, change func(m *rigger.PackageManifest)) []byte {
	t.Helper()

	var m rigger.PackageManifest

	out := slices.Clone(entries)
	found := false

	for i, e := range out {
		switch e.header.Name {
		case rigger.PackageManifestFile:
			if err := json.Unmarshal(e.data, &m); err != nil {
				t.Fatal(err)
			}
		case name:
			out[i].data, found = data, true
		}
	}

	if !found {
		t.Fatalf("the package has no file %s", name)
	}

	change(&m)

	manifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return repack(t, out, string(manifest))
}

// An archive without the manifest of a package is refused by LoadPackage,
// which only loads packages; LoadStackFiles still loads it.
func TestEngine_LoadPackage_NotAPackage(t *testing.T) {
	t.Parallel()

	files := stackFiles("rigger {\n  name = \"s\"\n}\n")
	e := engine(t)

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	archive, err := s.Archive()
	if err != nil {
		t.Fatal(err)
	}

	if _, diags := e.LoadPackage(t.Context(), archive); !rigger.IsNotPackage(diags) || !strings.Contains(diags.Error(), rigger.ErrNotPackage.Error()) {
		t.Errorf("diagnostics = %v, want the archive refused as no package", diags)
	}

	if _, diags := e.LoadStackFiles(t.Context(), archive); diags.HasErrors() {
		t.Errorf("LoadStackFiles: %v", diags)
	}

	if _, diags := e.LoadPackage(t.Context(), packed(t, e, files).Archive); diags.HasErrors() || rigger.IsNotPackage(diags) {
		t.Errorf("a package: %v", diags)
	}
}

// The digest a package records of a source is never taken as it is: the
// files of the source are digested again, and a file of one byte more, or
// a digest the files do not have, refuses the package.
func TestEngine_LoadPackage_DigestMismatch(t *testing.T) {
	t.Parallel()

	webFile := packedModules + webSlug + "/modules/web/" + metadataFile
	webWant := "module web: the files of " + webSource + " 1.0.0 do not match the digest the package records"

	t.Run("a file of a module", func(t *testing.T) {
		t.Parallel()

		tree, _ := threeTree(t)
		e := newSyncEngine(t, tree)
		entries := readPackage(t, packed(t, e, syncedFiles(t, e, stackFiles(threeStack))).Archive)

		data := append(slices.Clone(tree["modules/web/"+metadataFile].Data), '\n')

		_, diags := engine(t).LoadPackage(t.Context(), withFile(t, entries, webFile, data))
		if !diags.HasErrors() || !strings.Contains(diags.Error(), webWant) {
			t.Errorf("diagnostics = %v, want %q", diags, webWant)
		}
	})

	t.Run("the digest of the manifest", func(t *testing.T) {
		t.Parallel()

		archive := tampered(t, func(m *rigger.PackageManifest) {
			setSource(m, webName, func(ps *rigger.PackageSource) { ps.Digest = zeroDigest })
		})

		_, diags := engine(t).LoadPackage(t.Context(), archive)
		if !diags.HasErrors() || !strings.Contains(diags.Error(), webWant) {
			t.Errorf("diagnostics = %v, want %q", diags, webWant)
		}
	})

	t.Run("a file of a part", func(t *testing.T) {
		t.Parallel()

		tree := dataWithWeb(t)
		e := newSyncEngine(t, tree)
		entries := readPackage(t, packed(t, e, syncedFiles(t, e, stackFiles(siteStack))).Archive)

		name := packedParts + dataSlug + "/stacks/data/variables.hcl"

		data := append(slices.Clone(tree["stacks/data/variables.hcl"].Data), '\n')
		want := "part data: the files of acme/data 1.0.0 do not match the digest the package records"

		_, diags := engine(t).LoadPackage(t.Context(), withFile(t, entries, name, data))
		if !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
			t.Errorf("diagnostics = %v, want %q", diags, want)
		}
	})
}

// Files of a source changed together with the digest the manifest records
// of them pass the digest of the package, and are refused by the lock file
// of the stack, which pins the digest of every source it takes.
func TestEngine_LoadPackage_LockMismatch(t *testing.T) {
	t.Parallel()

	t.Run("a module", func(t *testing.T) {
		t.Parallel()

		tree, _ := threeTree(t)
		e := newSyncEngine(t, tree)
		entries := readPackage(t, packed(t, e, syncedFiles(t, e, stackFiles(threeStack))).Archive)

		file := "modules/web/" + metadataFile
		changed := maps.Clone(tree)
		changed[file] = &fstest.MapFile{Data: append(slices.Clone(tree[file].Data), '\n')}

		digest, err := engine(t).ModuleDigest(t.Context(), changed, "modules/web")
		if err != nil {
			t.Fatal(err)
		}

		archive := rewritten(t, entries, packedModules+webSlug+"/"+file, changed[file].Data, func(m *rigger.PackageManifest) {
			setSource(m, webName, func(ps *rigger.PackageSource) { ps.Digest = digest })
		})

		want := "the content of " + webSource + " 1.0.0 is not what the lock file records"
		if _, diags := engine(t).LoadPackage(t.Context(), archive); !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
			t.Errorf("diagnostics = %v, want %q", diags, want)
		}
	})

	t.Run("a part", func(t *testing.T) {
		t.Parallel()

		tree := dataWithWeb(t)
		e := newSyncEngine(t, tree)
		entries := readPackage(t, packed(t, e, syncedFiles(t, e, stackFiles(siteStack))).Archive)

		file := "stacks/data/variables.hcl"
		changed := maps.Clone(tree)
		changed[file] = &fstest.MapFile{Data: append(slices.Clone(tree[file].Data), '\n')}

		s, diags := engine(t).ReadStack(t.Context(), changed, "stacks/data")
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		digest, err := s.Digest()
		if err != nil {
			t.Fatal(err)
		}

		archive := rewritten(t, entries, packedParts+dataSlug+"/"+file, changed[file].Data, func(m *rigger.PackageManifest) {
			setSource(m, dataPart, func(ps *rigger.PackageSource) { ps.Digest = digest })
		})

		want := "the content of " + dataSource + " 1.0.0 is not what the lock file records"
		if _, diags := engine(t).LoadPackage(t.Context(), archive); !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
			t.Errorf("diagnostics = %v, want %q", diags, want)
		}
	})
}

// Every source the manifest records is matched with the release or part of
// the loaded stack that takes it, by the stack's own addresses and lock
// file: what the manifest says of a release is not taken for it.
func TestEngine_LoadPackage_ManifestOfTheStack(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		change   func(m *rigger.PackageManifest)
		expected string
	}{
		{
			name: "a release of another name",
			change: func(m *rigger.PackageManifest) {
				setSource(m, "db", func(ps *rigger.PackageSource) { ps.Release = "dbx" })
			},
			expected: rigger.PackageManifestFile + " records no source of the release db (./modules/db 1.0.0)",
		},
		{
			name: "two releases swapped",
			change: func(m *rigger.PackageManifest) {
				for i := range m.Sources {
					switch m.Sources[i].Release {
					case webName:
						m.Sources[i].Release = apiRelease
					case apiRelease:
						m.Sources[i].Release = webName
					}
				}
			},
			expected: rigger.PackageManifestFile + " records the release web as registry acme/api 1.0.0",
		},
		{
			name: "another version of a local module",
			change: func(m *rigger.PackageManifest) {
				setSource(m, "db", func(ps *rigger.PackageSource) { ps.Version = "9.9.9" })
			},
			expected: rigger.PackageManifestFile + " records the release db as local ./modules/db 9.9.9",
		},
		{
			name: "another digest of a local module",
			change: func(m *rigger.PackageManifest) {
				setSource(m, "db", func(ps *rigger.PackageSource) { ps.Digest = zeroDigest })
			},
			expected: "of the digest " + zeroDigest + "; the stack loads local ./modules/db 1.0.0",
		},
		{
			name: "a release twice",
			change: func(m *rigger.PackageManifest) {
				m.Sources = append(m.Sources, m.Sources[slices.IndexFunc(m.Sources, func(ps rigger.PackageSource) bool { return ps.Release == "db" })])
			},
			expected: rigger.PackageManifestFile + " records the release db twice",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := engine(t).LoadPackage(t.Context(), tampered(t, tt.change))
			if !diags.HasErrors() || !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %v, want %q", diags, tt.expected)
			}
		})
	}
}

// A local source of a package can't be signed: where the trust of the
// stack requires a signature, the package is refused, though the stack
// loads from its directory. A signed source of a registry passes.
func TestEngine_LoadPackage_LocalSource(t *testing.T) {
	t.Parallel()

	const stack = acmeRegistry + `
module "api" {
  source  = "` + apiSource + `"
  version = "~> 1.0"
}

module "db" {
  source = "./modules/db"
  values = { size = var.size, password = "!generate:db" }
}
`

	k := newTestKey(t)
	tree := apiTree(t, k)

	t.Run("required", func(t *testing.T) {
		t.Parallel()

		e := newSyncEngine(t, tree)
		files := syncedFiles(t, e, stackFiles(trusting(stack, k, true)))

		if _, diags := e.LoadStack(t.Context(), files, "s"); diags.HasErrors() {
			t.Fatalf("the directory does not load: %v", diags)
		}

		want := "db: a local source cannot be signed, and the trust of the stack site requires a signature"
		if _, diags := engine(t).LoadPackage(t.Context(), packed(t, e, files).Archive); !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
			t.Errorf("diagnostics = %v, want %q", diags, want)
		}
	})

	t.Run("not required", func(t *testing.T) {
		t.Parallel()

		e := newSyncEngine(t, tree)

		s, diags := engine(t).LoadPackage(t.Context(), packed(t, e, syncedFiles(t, e, stackFiles(trusting(stack, k, false)))).Archive)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		// The key of api is one of the trust of the stack, which no host
		// holds: api is not signed.
		want := []rigger.CheckedSource{
			{Release: apiRelease, Kind: rigger.SourceRegistry, Source: apiSource, Version: publishedVersion},
			{Release: "db", Kind: rigger.SourceLocal, Source: dbSource, Version: publishedVersion},
		}

		if got := s.CheckedSources(); !reflect.DeepEqual(got, want) {
			t.Errorf("CheckedSources() = %+v, want %+v", got, want)
		}
	})
}

// The plain files of a stack and of a local part are local files: a trust
// that requires a signature refuses them as it refuses a local module, and
// the plain release of the stack is a local source no key signed, so that
// an admission rule on release.sources sees it.
func TestEngine_LoadPackage_PlainFiles(t *testing.T) {
	t.Parallel()

	k := newTestKey(t)

	const site = "rigger {\n  name = \"site\"\n}\n"

	plainStack := func(stack string) fstest.MapFS {
		return fstest.MapFS{
			stackPath:         {Data: []byte(stack)},
			"s/" + workerFile: {Data: []byte(workerJob)},
		}
	}

	t.Run("required by the stack", func(t *testing.T) {
		t.Parallel()

		e := engine(t)

		want := "site (the plain files of the stack): a local source cannot be signed, and the trust of the stack site requires a signature"
		if _, diags := e.LoadPackage(t.Context(), packed(t, e, plainStack(trusting(site, k, true))).Archive); !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
			t.Errorf("diagnostics = %v, want %q", diags, want)
		}
	})

	t.Run("not required", func(t *testing.T) {
		t.Parallel()

		e := engine(t)

		s, diags := e.LoadPackage(t.Context(), packed(t, e, plainStack(trusting(site, k, false))).Archive)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		want := []rigger.CheckedSource{{Release: "site", Kind: rigger.SourceLocal, Source: "."}}
		if got := s.CheckedSources(); !reflect.DeepEqual(got, want) {
			t.Errorf("CheckedSources() = %+v, want %+v", got, want)
		}
	})

	t.Run("beside a module of a registry", func(t *testing.T) {
		t.Parallel()

		stack := acmeRegistry + "\nmodule \"api\" {\n  source  = \"" + apiSource + "\"\n  version = \"~> 1.0\"\n}\n"
		e := newSyncEngine(t, apiTree(t, k))
		files := syncedFiles(t, e, plainStack(stack))

		// A host that has acme as a registry and holds the key of api.
		s, err := loadOnHost(t, packed(t, e, files).Archive, func(req source.Request) (rigger.SourceTrust, error) {
			if req.Source != apiSource {
				return rigger.SourceTrust{}, nil
			}

			return rigger.SourceTrust{TrustedKeys: [][]string{{k.pem}}, Registry: true}, nil
		})
		if err != nil {
			t.Fatal(err)
		}

		want := []rigger.CheckedSource{
			{Release: "site", Kind: rigger.SourceLocal, Source: "."},
			{Release: apiRelease, Kind: rigger.SourceRegistry, Source: apiSource, Version: publishedVersion, Signed: true},
		}
		if got := s.CheckedSources(); !reflect.DeepEqual(got, want) {
			t.Errorf("CheckedSources() = %+v, want %+v", got, want)
		}
	})

	t.Run("required by a local part", func(t *testing.T) {
		t.Parallel()

		files := fstest.MapFS{
			stackPath:                     {Data: []byte(site + "\npart \"fleet\" {\n  source = \"./parts/fleet\"\n}\n")},
			"s/" + fleetStack:             {Data: []byte(trusting(fleetRigger, k, true))},
			"s/parts/fleet/" + workerFile: {Data: []byte(workerJob)},
		}
		e := engine(t)

		want := "fleet (the plain files of the part): a local source cannot be signed, and the trust of the part fleet requires a signature"
		if _, diags := e.LoadPackage(t.Context(), packed(t, e, files).Archive); !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
			t.Errorf("diagnostics = %v, want %q", diags, want)
		}
	})
}

// The local files of a published part are vouched for by the signature of
// the part: a trust that requires a signature takes them. They are signed
// as the part is, by a key the host holds, not by one of the trust of the
// stack.
func TestEngine_LoadPackage_LocalFilesOfAPublishedPart(t *testing.T) {
	t.Parallel()

	k := newTestKey(t)
	tree := dataWithWeb(t)
	k.signStack(t, tree, "stacks/data", "data")

	partOnly, _, _ := strings.Cut(siteStack, "module \"app\"")
	e := newSyncEngine(t, tree)
	archive := packed(t, e, syncedFiles(t, e, stackFiles(trusting(partOnly, k, true)))).Archive

	s, diags := engine(t).LoadPackage(t.Context(), archive)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	want := []rigger.CheckedSource{
		{Release: dataPart, Part: dataPart, Kind: rigger.SourcePublished, Source: dataSource, Version: publishedVersion},
		{Release: dataDBRelease, Part: dataPart, Kind: rigger.SourceLocal, Source: dbSource, Version: publishedVersion},
		{Release: "data-web", Part: dataPart, Kind: rigger.SourceGit, Source: webSource, Version: publishedVersion},
	}

	if got := s.CheckedSources(); !reflect.DeepEqual(got, want) {
		t.Errorf("CheckedSources() = %+v, want %+v", got, want)
	}

	// A host whose rules hold the key, and that has acme as a registry.
	s, err := loadOnHost(t, archive, func(req source.Request) (rigger.SourceTrust, error) {
		if req.Source != dataSource {
			return rigger.SourceTrust{}, nil
		}

		return rigger.SourceTrust{TrustedKeys: [][]string{{k.pem}}, Registry: true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	want[0].Signed, want[1].Signed = true, true

	if got := s.CheckedSources(); !reflect.DeepEqual(got, want) {
		t.Errorf("CheckedSources() on the host = %+v, want %+v", got, want)
	}
}

// packageHost is the fetcher of a host that fetches nothing and has rules
// of its own for the sources of a package (rigger.PackageTrust).
type packageHost struct {
	failingFetcher

	trust func(req source.Request) (rigger.SourceTrust, error)
}

func (h packageHost) PackageTrust(_ context.Context, req source.Request) (rigger.SourceTrust, error) {
	return h.trust(req)
}

// loadOnHost loads the package archive with an engine whose host fetches
// nothing and has the rules trust for its sources.
func loadOnHost(t *testing.T, archive []byte, trust func(req source.Request) (rigger.SourceTrust, error)) (*rigger.Stack, error) {
	t.Helper()

	host, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(packageHost{t: t, trust: trust}))
	if err != nil {
		t.Fatal(err)
	}

	s, diags := host.LoadPackage(t.Context(), archive)
	if diags.HasErrors() {
		return nil, diags
	}

	return s, nil
}

// keyRules are rules of a host that require the key k for the source src,
// and nothing of any other.
func keyRules(k testKey, src string) func(req source.Request) (rigger.SourceTrust, error) {
	return func(req source.Request) (rigger.SourceTrust, error) {
		if req.Source != src {
			return rigger.SourceTrust{}, nil
		}

		return rigger.SourceTrust{TrustedKeys: [][]string{{k.pem}}}, nil
	}
}

// The rules of the host for the sources of a package are those of a source
// it fetches itself: its keys are required, and its index must list the
// digest.
func TestEngine_LoadPackage_HostTrust(t *testing.T) {
	t.Parallel()

	k := newTestKey(t)
	tree := apiTree(t, k)
	e := newSyncEngine(t, tree)
	archive := packed(t, e, syncedFiles(t, e, stackFiles(threeStack))).Archive

	load := func(t *testing.T, trust func(req source.Request) (rigger.SourceTrust, error)) (*rigger.Stack, error) {
		t.Helper()

		return loadOnHost(t, archive, trust)
	}

	keysOf := func(src string) func(req source.Request) (rigger.SourceTrust, error) {
		return keyRules(k, src)
	}

	t.Run("signed by a key of the host", func(t *testing.T) {
		t.Parallel()

		s, err := load(t, keysOf(apiSource))
		if err != nil {
			t.Fatal(err)
		}

		checked := s.CheckedSources()
		if i := slices.IndexFunc(checked, func(c rigger.CheckedSource) bool { return c.Release == apiRelease }); i < 0 || !checked[i].Signed {
			t.Errorf("CheckedSources() = %+v, want api signed", checked)
		}
	})

	t.Run("not signed by a key of the host", func(t *testing.T) {
		t.Parallel()

		if _, err := load(t, keysOf(webSource)); err == nil || !strings.Contains(err.Error(), rigger.ErrNotTrusted.Error()) {
			t.Errorf("err = %v, want %v", err, rigger.ErrNotTrusted)
		}
	})

	t.Run("refused by the host", func(t *testing.T) {
		t.Parallel()

		refused := errors.New("the host takes no source of git")

		_, err := load(t, func(req source.Request) (rigger.SourceTrust, error) {
			if req.Source == webSource {
				return rigger.SourceTrust{}, refused
			}

			return rigger.SourceTrust{}, nil
		})
		if err == nil || !strings.Contains(err.Error(), refused.Error()) {
			t.Errorf("err = %v, want %v", err, refused)
		}
	})

	t.Run("another digest in the index of the host", func(t *testing.T) {
		t.Parallel()

		_, err := load(t, func(req source.Request) (rigger.SourceTrust, error) {
			if req.Source != webSource {
				return rigger.SourceTrust{}, nil
			}

			return rigger.SourceTrust{Listing: &source.Listing{Name: webName, Digest: zeroDigest}}, nil
		})
		if want := "is not what the index lists"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	})
}

// The trust of a stack is what the client sends: a key of it lets a
// source load where the trust requires a signature, and refuses one it
// does not sign, but it does not make the source signed. A key the host
// holds does.
func TestEngine_LoadPackage_TrustOfTheStack(t *testing.T) {
	t.Parallel()

	const stack = acmeRegistry + `
module "api" {
  source  = "` + apiSource + `"
  version = "~> 1.0"
}
`

	k := newTestKey(t)
	tree := apiTree(t, k)
	e := newSyncEngine(t, tree)
	archive := packed(t, e, syncedFiles(t, e, stackFiles(trusting(stack, k, true)))).Archive

	apiOf := func(t *testing.T, s *rigger.Stack) rigger.CheckedSource {
		t.Helper()

		checked := s.CheckedSources()
		if len(checked) != 1 || checked[0].Release != apiRelease {
			t.Fatalf("CheckedSources() = %+v, want api alone", checked)
		}

		return checked[0]
	}

	t.Run("a key of the stack", func(t *testing.T) {
		t.Parallel()

		s, diags := engine(t).LoadPackage(t.Context(), archive)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		if api := apiOf(t, s); api.Signed {
			t.Errorf("api = %+v, want it not signed", api)
		}
	})

	t.Run("a key of the host", func(t *testing.T) {
		t.Parallel()

		s, err := loadOnHost(t, archive, keyRules(k, apiSource))
		if err != nil {
			t.Fatal(err)
		}

		if api := apiOf(t, s); !api.Signed {
			t.Errorf("api = %+v, want it signed", api)
		}
	})

	t.Run("another key of the stack", func(t *testing.T) {
		t.Parallel()

		other := newTestKey(t)
		changed := withFile(t, readPackage(t, archive), "stack.hcl", []byte(trusting(stack, other, true)))

		if _, diags := engine(t).LoadPackage(t.Context(), changed); !diags.HasErrors() || !strings.Contains(diags.Error(), rigger.ErrNotTrusted.Error()) {
			t.Errorf("diagnostics = %v, want %v", diags, rigger.ErrNotTrusted)
		}
	})
}

// The kind of a source is the host's to say: a source of a registry block
// of the stack, or a part, is of a registry only when the host has its
// repository as one, and of git otherwise; a git address of a repository
// the host has as a registry is of a registry. Without a host the kind is
// that of the address.
func TestEngine_LoadPackage_HostKind(t *testing.T) {
	t.Parallel()

	tree, _ := threeTree(t)
	e := newSyncEngine(t, tree)
	three := packed(t, e, syncedFiles(t, e, stackFiles(threeStack))).Archive

	site := newSyncEngine(t, dataWithWeb(t))
	parts := packed(t, site, syncedFiles(t, site, stackFiles(siteStack))).Archive

	knows := func(sources ...string) func(req source.Request) (rigger.SourceTrust, error) {
		return func(req source.Request) (rigger.SourceTrust, error) {
			return rigger.SourceTrust{Registry: slices.Contains(sources, req.Source)}, nil
		}
	}

	tests := []struct {
		name     string
		archive  []byte
		trust    func(req source.Request) (rigger.SourceTrust, error)
		expected map[string]string
	}{
		{
			name: "a host that has no registry", archive: three, trust: knows(),
			expected: map[string]string{apiRelease: rigger.SourceGit, webName: rigger.SourceGit, "db": rigger.SourceLocal},
		},
		{
			name: "a host that has the registries", archive: three, trust: knows(apiSource, webSource),
			expected: map[string]string{apiRelease: rigger.SourceRegistry, webName: rigger.SourceRegistry, "db": rigger.SourceLocal},
		},
		{
			name: "a part of a registry the host does not have", archive: parts, trust: knows(),
			expected: map[string]string{dataPart: rigger.SourceGit},
		},
		{
			name: "a part of a registry the host has", archive: parts, trust: knows(dataSource),
			expected: map[string]string{dataPart: rigger.SourcePublished},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s, err := loadOnHost(t, tt.archive, tt.trust)
			if err != nil {
				t.Fatal(err)
			}

			got := map[string]string{}

			for _, c := range s.CheckedSources() {
				if _, ok := tt.expected[c.Release]; ok {
					got[c.Release] = c.Kind
				}
			}

			if !maps.Equal(got, tt.expected) {
				t.Errorf("kinds = %v, want %v", got, tt.expected)
			}
		})
	}
}

// A host may check a source by its own copy: files of the digest of the
// copy load, files of another digest are refused with the commit of the
// copy, and a source the host has no copy of loads as it is.
func TestEngine_LoadPackage_HostCopy(t *testing.T) {
	t.Parallel()

	tree, _ := threeTree(t)
	e := newSyncEngine(t, tree)
	archive := packed(t, e, syncedFiles(t, e, stackFiles(threeStack))).Archive

	digest, err := engine(t).ModuleDigest(t.Context(), tree, "modules/web")
	if err != nil {
		t.Fatal(err)
	}

	const commit = "0123456789abcdef0123456789abcdef01234567"

	copyOf := func(c *rigger.SourceCopy) func(req source.Request) (rigger.SourceTrust, error) {
		return func(req source.Request) (rigger.SourceTrust, error) {
			if req.Source != webSource {
				return rigger.SourceTrust{}, nil
			}

			return rigger.SourceTrust{Registry: c != nil, Copy: c}, nil
		}
	}

	if _, err := loadOnHost(t, archive, copyOf(&rigger.SourceCopy{Commit: commit, Digest: digest})); err != nil {
		t.Errorf("a source of the digest of the copy: %v", err)
	}

	if _, err := loadOnHost(t, archive, copyOf(nil)); err != nil {
		t.Errorf("a source without a copy: %v", err)
	}

	want := "module web: the files of " + webSource + " 1.0.0 differ from the registry's copy at " + commit

	_, err = loadOnHost(t, archive, copyOf(&rigger.SourceCopy{Commit: commit, Digest: zeroDigest}))
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("a source of another digest = %v, want %q", err, want)
	}
}

// A published stack fetched as a package is the stack the package by its
// name loads: its origin is kept, its own files are vouched for by it, and
// after the package by name is applied its plan changes nothing.
func TestEngine_FetchPackage(t *testing.T) {
	t.Parallel()

	tree := dataWithWeb(t)

	byName, diags := newSyncEngine(t, tree).PackageByName(t.Context(), dataSource, "~> 1.0")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	f := newFakeCluster()

	first, plan := planPackage(t, f, byName)
	if _, diags := first.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	_, again := planPackage(t, f, byName)

	e, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(repoFetcher{tree: tree, version: publishedVersion}))
	if err != nil {
		t.Fatal(err)
	}

	s, diags := e.FetchPackage(t.Context(), dataSource, "~> 1.0")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if o := s.Origin(); o == nil || o.Source != dataSource || o.Version != publishedVersion {
		t.Errorf("Origin() = %+v, want acme/data %s", o, publishedVersion)
	}

	want := []rigger.CheckedSource{
		{Release: "db", Kind: rigger.SourceLocal, Source: dbSource, Version: publishedVersion},
		{Release: webName, Kind: rigger.SourceGit, Source: webSource, Version: publishedVersion},
	}

	if got := s.CheckedSources(); !reflect.DeepEqual(got, want) {
		t.Errorf("CheckedSources() = %+v, want %+v", got, want)
	}

	fetched, diags := e.PlanStack(t.Context(), s, nil)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	// The modules of the stack fetched record the commit of its origin, as
	// those of FetchStack do; the package by name has no origin.
	if got, want := withoutCommit(plannedOf(fetched)), withoutCommit(plannedOf(again)); !reflect.DeepEqual(got, want) {
		t.Errorf("the plan fetched as a package:\n%+v\nof the package by name:\n%+v", got, want)
	}

	checkUnchanged(t, fetched)
}

// The plain files of a published stack fetched as a package are a local
// source of the stack, as its local modules are: signed as the stack is.
func TestEngine_FetchPackage_PlainFiles(t *testing.T) {
	t.Parallel()

	tree := publishedData()
	tree["stacks/data/"+readerFile] = &fstest.MapFile{Data: []byte(readerPolicy)}

	e := newSyncEngine(t, tree)

	s, diags := e.FetchPackage(t.Context(), dataSource, "~> 1.0")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	want := []rigger.CheckedSource{
		{Release: dataPart, Kind: rigger.SourceLocal, Source: ".", Version: publishedVersion},
		{Release: "db", Kind: rigger.SourceLocal, Source: dbSource, Version: publishedVersion},
	}

	if got := s.CheckedSources(); !reflect.DeepEqual(got, want) {
		t.Errorf("CheckedSources() = %+v, want %+v", got, want)
	}
}

// withoutCommit is p without the commits of the modules.
func withoutCommit(p []planned) []planned {
	for i := range p {
		p[i].Module.Commit = ""
	}

	return p
}

// checkUnchanged checks that the plan changes no release.
func checkUnchanged(t *testing.T, plan *rigger.StackPlan) {
	t.Helper()

	for _, r := range plan.Releases {
		if r.Action != rigger.ActionUnchanged {
			t.Errorf("the release %s of the stack applied is planned as %s, want unchanged", r.Release.Name, r.Action)
		}
	}
}
