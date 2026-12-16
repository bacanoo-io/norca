// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/sign"
)

// The modules of the package of the tests: web of a git address, api of the
// registry acme, signed, and the local db.
const (
	apiSource   = "acme/api"
	apiSlug     = "acme_api_1.0.0"
	apiMetadata = "module {\n  name    = \"api\"\n  version = \"1.0.0\"\n}\n"
	threeStack  = acmeRegistry + `
module "web" {
  source  = "` + webSource + `"
  version = "~> 1.0"
}

module "api" {
  source  = "` + apiSource + `"
  version = "~> 1.0"
}

module "db" {
  source = "./modules/db"
  values = { size = var.size, password = "!generate:db" }
}
`
)

// threeTree is the repository of web and api, api signed by a fresh key;
// it returns the signature as the manifest records it.
func threeTree(t *testing.T) (fstest.MapFS, string) {
	t.Helper()

	tree := webTree()
	tree["modules/api/"+metadataFile] = &fstest.MapFile{Data: []byte(apiMetadata)}

	digest, err := engine(t).ModuleDigest(t.Context(), tree, "modules/api")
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

	sig, err := sign.Sign(key, digest, "api", publishedVersion)
	if err != nil {
		t.Fatal(err)
	}

	data, err := json.Marshal(sig)
	if err != nil {
		t.Fatal(err)
	}

	tree[path.Join("modules/api", sign.SignatureDir, sign.FileName(id))] = &fstest.MapFile{Data: data}

	return tree, string(data)
}

// archiveEntry is an entry of the archive of a package.
type archiveEntry struct {
	header *tar.Header
	data   []byte
}

// readPackage reads the entries of the archive of a package in their order,
// and checks its gzip header: no name, no time.
func readPackage(t *testing.T, archive []byte) []archiveEntry {
	t.Helper()

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}

	if gz.Name != "" || !gz.ModTime.IsZero() {
		t.Errorf("the gzip header has the name %q and the time %v, want none", gz.Name, gz.ModTime)
	}

	tr := tar.NewReader(gz)

	var out []archiveEntry

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}

		if err != nil {
			t.Fatal(err)
		}

		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}

		out = append(out, archiveEntry{header: h, data: data})
	}
}

// entryNames are the names of the entries.
func entryNames(entries []archiveEntry) []string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.header.Name)
	}

	return names
}

// packed packs the stack s of files with e.
func packed(t *testing.T, e *rigger.Engine, files fstest.MapFS) *rigger.Package {
	t.Helper()

	p, diags := e.Package(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return p
}

// The directories of a package that hold the modules and parts of sources.
const (
	packedModules = ".rigger-sources/modules/"
	packedParts   = ".rigger-sources/parts/"
)

// checkPackageLayout checks the entries of the package of threeStack, whose
// files are files: every file of the stack directory, its lock file
// included, at the root as it is; each module of a source in its own
// directory at its path in the repository; no signature file.
func checkPackageLayout(t *testing.T, entries []archiveEntry, files fstest.MapFS) {
	t.Helper()

	names := entryNames(entries)

	for _, want := range []string{
		rigger.PackageManifestFile, "modules/db/" + metadataFile,
		packedModules + webSlug + "/modules/web/" + metadataFile,
		packedModules + apiSlug + "/modules/api/" + metadataFile,
	} {
		if !slices.Contains(names, want) {
			t.Errorf("the package has no %s: %v", want, names)
		}
	}

	for _, name := range []string{"stack.hcl", "rigger.lock.hcl"} {
		i := slices.Index(names, name)
		if i < 0 || !bytes.Equal(entries[i].data, files["s/"+name].Data) {
			t.Errorf("the package does not have the %s of the stack as it is", name)
		}
	}

	for _, name := range names {
		if strings.Contains(name, sign.SignatureDir) {
			t.Errorf("the package has %s", name)
		}
	}
}

func TestPackage_Local(t *testing.T) {
	t.Parallel()

	tree, apiSig := threeTree(t)
	e := newSyncEngine(t, tree)
	files := syncedFiles(t, e, stackFiles(threeStack))
	p := packed(t, e, files)

	entries := readPackage(t, p.Archive)
	names := entryNames(entries)

	checkPackageLayout(t, entries, files)

	digest := func(root fstest.MapFS, dir string) string {
		t.Helper()

		d, err := engine(t).ModuleDigest(t.Context(), root, dir)
		if err != nil {
			t.Fatal(err)
		}

		return d
	}

	want := rigger.PackageManifest{
		Format: rigger.PackageFormat, Stack: "site",
		Sources: []rigger.PackageSource{
			{
				Release: "web", Kind: rigger.SourceGit, Source: webSource, Version: publishedVersion, Digest: digest(tree, "modules/web"),
				Dir: packedModules + webSlug,
			},
			{
				Release: "api", Kind: rigger.SourceRegistry, Source: apiSource, Version: publishedVersion, Digest: digest(tree, "modules/api"),
				Signatures: []string{apiSig}, Dir: packedModules + apiSlug,
			},
			{Release: "db", Kind: rigger.SourceLocal, Source: "./modules/db", Version: "1.0.0", Digest: digest(files, "s/modules/db")},
		},
	}

	if !reflect.DeepEqual(p.Manifest, want) {
		t.Errorf("Manifest =\n%+v\nwant\n%+v", p.Manifest, want)
	}

	// The manifest in the archive is the one of the package, and the loaded
	// stack keeps it.
	i := slices.Index(names, rigger.PackageManifestFile)

	var inArchive rigger.PackageManifest
	if err := json.Unmarshal(entries[i].data, &inArchive); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(inArchive, want) {
		t.Errorf("the manifest in the archive =\n%+v\nwant\n%+v", inArchive, want)
	}

	// It loads and validates with an engine that fetches nothing.
	offline := engine(t)

	s, diags := offline.LoadStackFiles(t.Context(), p.Archive)
	if diags.HasErrors() {
		t.Fatalf("the package does not load without a fetcher: %v", diags)
	}

	if got := s.PackageManifest(); got == nil || !reflect.DeepEqual(*got, want) {
		t.Errorf("PackageManifest of the loaded stack = %+v, want %+v", got, want)
	}

	if diags := offline.ValidateStack(t.Context(), s, nil); diags.HasErrors() {
		t.Errorf("the package does not validate: %v", diags)
	}
}

// A local module or part outside the directory of the stack is packed: the
// archive holds the directory over them, with the stack in it.
func TestPackage_OutsideTheStack(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"stacks/eu/stack.hcl": {Data: []byte("rigger {\n  name = \"eu\"\n}\n\npart \"fleet\" {\n  source = \"../../fleet\"\n}\n")},
		"fleet/stack.hcl":     {Data: []byte(fleetStackM)},
		"fleet/" + moduleM:    {Data: []byte(emptyModule)},
		"unrelated/file.txt":  {Data: []byte("not packed\n")},
	}

	e := engine(t)

	p, diags := e.Package(t.Context(), files, "stacks/eu")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	names := entryNames(readPackage(t, p.Archive))
	want := []string{".rigger-stack.json", "fleet/" + moduleM, "fleet/stack.hcl", rigger.PackageManifestFile, "stacks/eu/stack.hcl"}

	if !slices.Equal(names, want) {
		t.Errorf("entries = %v, want %v", names, want)
	}

	sources := make([]string, 0, len(p.Manifest.Sources))
	for _, s := range p.Manifest.Sources {
		sources = append(sources, fmt.Sprintf("%s/%s/%s/%s", s.Release, s.Part, s.Kind, s.Source))
	}

	if want := []string{"fleet/fleet/local/../../fleet", "fleet-m/fleet/local/./modules/m"}; !slices.Equal(sources, want) {
		t.Errorf("sources = %v, want %v", sources, want)
	}

	s, diags := e.LoadStackFiles(t.Context(), p.Archive)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if s.Dir() != "stacks/eu" {
		t.Errorf("the stack is in %s of the package, want stacks/eu", s.Dir())
	}
}

func TestPackage_Deterministic(t *testing.T) {
	t.Parallel()

	pack := func() *rigger.Package {
		tree, _ := threeTree(t)
		// The signature differs each time (a fresh key): leave it out.
		for name := range tree {
			if strings.Contains(name, sign.SignatureDir) {
				delete(tree, name)
			}
		}

		e := newSyncEngine(t, tree)

		return packed(t, e, syncedFiles(t, e, stackFiles(threeStack)))
	}

	first, second := pack(), pack()
	if !bytes.Equal(first.Archive, second.Archive) {
		t.Fatal("two packages of the same stack differ")
	}

	entries := readPackage(t, first.Archive)
	names := entryNames(entries)

	if !slices.IsSorted(names) {
		t.Errorf("the entries are not sorted: %v", names)
	}

	for _, e := range entries {
		h := e.header
		if !h.ModTime.Equal(time.Unix(0, 0)) || h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" ||
			h.Mode != 0o644 || h.Typeflag != tar.TypeReg {
			t.Errorf("the entry %s: time %v, owner %d:%d (%q:%q), mode %o, type %c; want a plain file of 0644 at 0 of no owner",
				h.Name, h.ModTime, h.Uid, h.Gid, h.Uname, h.Gname, h.Mode, h.Typeflag)
		}
	}
}

// The digest of a package is that of its archive: the same stack packed
// twice has one digest, which the servers compare with what they applied
// last; another stack has another.
func TestPackage_Digest(t *testing.T) {
	t.Parallel()

	pack := func(stack string) *rigger.Package {
		tree, _ := threeTree(t)
		// The signature differs each time (a fresh key): leave it out.
		for name := range tree {
			if strings.Contains(name, sign.SignatureDir) {
				delete(tree, name)
			}
		}

		e := newSyncEngine(t, tree)

		return packed(t, e, syncedFiles(t, e, stackFiles(stack)))
	}

	first, second := pack(threeStack), pack(threeStack)
	if first.Digest() != second.Digest() {
		t.Fatalf("the same stack packed twice has the digests %s and %s", first.Digest(), second.Digest())
	}

	sum := sha256.Sum256(first.Archive)
	if want := "sha256:" + hex.EncodeToString(sum[:]); first.Digest() != want {
		t.Errorf("the digest is %s, want %s", first.Digest(), want)
	}

	if other := pack(threeStack + "\n# another stack\n"); other.Digest() == first.Digest() {
		t.Errorf("another stack has the same digest %s", other.Digest())
	}
}

// A loaded stack packs as its directory does.
func TestStack_Package(t *testing.T) {
	t.Parallel()

	tree, _ := threeTree(t)
	e := newSyncEngine(t, tree)
	files := syncedFiles(t, e, stackFiles(threeStack))

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	p, diags := s.Package()
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if want := packed(t, e, files); !bytes.Equal(p.Archive, want.Archive) {
		t.Error("the package of the loaded stack differs from that of its directory")
	}
}

// randomBytes are n bytes that do not compress.
func randomBytes(t *testing.T, n int) []byte {
	t.Helper()

	out := make([]byte, n)
	if _, err := rand.Read(out); err != nil {
		t.Fatal(err)
	}

	return out
}

// mib writes a size of a whole number of MiB as the refusal does.
func mib(n int) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

// A package over a bound of LoadStackFiles is refused with the bound and
// the largest files, not sent to be refused there (Review Focus 5).
func TestPackage_SizeLimit(t *testing.T) {
	t.Parallel()

	t.Run("compressed", func(t *testing.T) {
		t.Parallel()

		limit := rigger.MaxPackageBytes
		sizes := map[string]int{"files/a.bin": limit/2 + 1<<20, "files/b.bin": limit/2 - 2<<20, "files/c.bin": 2 << 20}

		files := stackFiles("rigger {\n  name = \"big\"\n}\n")
		for name, n := range sizes {
			files["s/"+name] = &fstest.MapFile{Data: randomBytes(t, n)}
		}

		_, diags := engine(t).Package(t.Context(), files, "s")
		if !diags.HasErrors() {
			t.Fatal("a package over the limit is packed")
		}

		detail := diags[0].Detail
		prefix := "the package is " + mib(limit + 1<<20)[:2]
		tail := fmt.Sprintf(" MiB compressed, over the limit of %d MiB; the largest files: files/a.bin (%s), files/b.bin (%s), files/c.bin (%s), ",
			limit>>20, mib(sizes["files/a.bin"]), mib(sizes["files/b.bin"]), mib(sizes["files/c.bin"]))

		if !strings.HasPrefix(detail, prefix) || !strings.Contains(detail, tail) {
			t.Errorf("the refusal is %q, want %q...%q", detail, prefix, tail)
		}

		// Five files at most.
		if n := strings.Count(detail, " ("); n != 5 {
			t.Errorf("the refusal names %d files, want 5: %s", n, detail)
		}
	})

	t.Run("the files of the stack", func(t *testing.T) {
		t.Parallel()

		// One file of the stack alone is over the bound: the files are
		// refused as they are read, with the largest of them.
		files := stackFiles("rigger {\n  name = \"big\"\n}\n")
		files["s/files/big.bin"] = &fstest.MapFile{Data: make([]byte, 70<<20)}

		_, diags := engine(t).Package(t.Context(), files, "s")
		if !diags.HasErrors() {
			t.Fatal("a package over the limit is packed")
		}

		const want = "the files are more than 64 MiB, over the limit; the largest files: s/files/big.bin (70.0 MiB)"
		if detail := diags[0].Detail; !strings.HasPrefix(detail, want) {
			t.Errorf("the refusal is %q, want it to start with %q", detail, want)
		}
	})

	t.Run("uncompressed", func(t *testing.T) {
		t.Parallel()

		// Each source is under the bound of its own files (and a module
		// under the bounds of a module); together they are over the bound
		// of the files of a package.
		tree := webTree()
		for i := range 15 {
			tree[fmt.Sprintf("modules/web/files/z%02d.bin", i)] = &fstest.MapFile{Data: make([]byte, 1<<20)}
		}

		files := stackFiles(webStack)
		files["s/files/zero.bin"] = &fstest.MapFile{Data: make([]byte, 50<<20)}

		e := newSyncEngine(t, tree)

		_, diags := e.Package(t.Context(), syncedFiles(t, e, files), "s")
		if !diags.HasErrors() {
			t.Fatal("a package over the limit is packed")
		}

		const want = " MiB uncompressed, over the limit of 64 MiB; the largest files: files/zero.bin (50.0 MiB), " +
			packedModules + webSlug + "/modules/web/files/z00.bin (1.0 MiB), "
		if detail := diags[0].Detail; !strings.HasPrefix(detail, "the package is 65.") || !strings.Contains(detail, want) {
			t.Errorf("the refusal is %q, want it to contain %q", detail, want)
		}
	})
}

// A file where the manifest of the package lies is refused, not taken for
// the manifest: no stack or module may have it at its top.
func TestPackage_ManifestNameTaken(t *testing.T) {
	t.Parallel()

	inStack := stackFiles("rigger {\n  name = \"s\"\n}\n")
	inStack["s/"+rigger.PackageManifestFile] = &fstest.MapFile{Data: []byte("{}")}

	inModule := fstest.MapFS{
		"s/stack.hcl":              {Data: []byte("rigger {\n  name = \"s\"\n}\n\nmodule \"m\" {\n  source = \"../\"\n}\n")},
		metadataFile:               {Data: []byte(emptyModule)},
		rigger.PackageManifestFile: {Data: []byte("{}")},
	}

	for name, files := range map[string]fstest.MapFS{"stack": inStack, "module": inModule} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, diags := engine(t).Package(t.Context(), files, "s")
			if !diags.HasErrors() || !strings.Contains(diags.Error(), rigger.PackageManifestFile) {
				t.Errorf("diagnostics = %v, want the file refused", diags)
			}
		})
	}
}

// repack writes entries into an archive again, the manifest of the package
// replaced by manifest.
func repack(t *testing.T, entries []archiveEntry, manifest string) []byte {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for _, e := range entries {
		data := e.data
		if e.header.Name == rigger.PackageManifestFile {
			data = []byte(manifest)
		}

		if err := tw.WriteHeader(&tar.Header{Name: e.header.Name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}

		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// LoadStackFiles takes the manifest of a package of its format only, and a
// stack sent as files without one has none.
func TestLoadStackFiles_PackageManifest(t *testing.T) {
	t.Parallel()

	files := stackFiles("rigger {\n  name = \"s\"\n}\n")
	e := engine(t)
	entries := readPackage(t, packed(t, e, files).Archive)

	tests := []struct {
		name, manifest, expected string
	}{
		{name: "another format", manifest: `{"format": "rigger.norca.io/package/v9", "stack": "s"}`, expected: `is of the format "rigger.norca.io/package/v9"`},
		{name: "not JSON", manifest: `{`, expected: rigger.PackageManifestFile},
		{
			name:     "a signature that is none",
			manifest: `{"format": "` + rigger.PackageFormat + `", "stack": "s", "sources": [{"release": "m", "signatures": ["x"]}]}`,
			expected: "a signature of",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := e.LoadStackFiles(t.Context(), repack(t, entries, tt.manifest))
			if !diags.HasErrors() || !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %v, want %q", diags, tt.expected)
			}
		})
	}

	t.Run("twice", func(t *testing.T) {
		t.Parallel()

		twice := append(slices.Clone(entries), entries[slices.IndexFunc(entries, func(e archiveEntry) bool {
			return e.header.Name == rigger.PackageManifestFile
		})])

		manifest := `{"format": "` + rigger.PackageFormat + `", "stack": "s"}`
		if _, diags := e.LoadStackFiles(t.Context(), repack(t, twice, manifest)); !diags.HasErrors() || !strings.Contains(diags.Error(), "more than one") {
			t.Errorf("diagnostics = %v, want the second manifest refused", diags)
		}
	})

	t.Run("files of a stack", func(t *testing.T) {
		t.Parallel()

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

		if m := loaded.PackageManifest(); m != nil {
			t.Errorf("a stack sent as files has the manifest %+v", m)
		}
	})
}
