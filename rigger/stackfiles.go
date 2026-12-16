// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/internal/targz"
	"github.com/bacanoo-io/norca/rigger/oplog"
	"github.com/bacanoo-io/norca/rigger/source"
)

// A local stack sent as files (design/rig-integration.md 4.2 d of norca): a
// client packs the files a loaded stack reads, and a server loads the stack
// from them to plan and apply it itself (4.6). The archive is a gzip
// compressed tar of the files at their paths in the root the stack was
// loaded from, and a manifest that names the directory of the stack. A
// local module is sent the same way (Module.Archive, LoadModuleFiles).

// stackManifest is the name of the manifest in an archive of a stack.
const stackManifest = ".rigger-stack.json"

// The bounds of an archive of a stack: its size compressed and uncompressed,
// and its number of files.
const (
	maxStackArchiveBytes = 16 << 20
	maxStackFilesBytes   = 64 << 20
	maxStackFiles        = 4096
)

type stackArchiveManifest struct {
	// Dir is the directory of the stack in the archive.
	Dir string `json:"dir"`
}

// Archive packs the files of a local stack: every regular file of its
// directory, and of the directories of its local modules and their child
// modules. Files and directories whose name starts with a dot are left out.
// They are no part of a stack or a module (the digest leaves them out, and
// nothing of the language reads them), and a server never needs them:
// .rigger/ holds the local state of the stack, its generated secrets among
// them, and a working directory keeps secrets in files as .env and .netrc.
// A stack fetched from a source has no local files to pack: the server
// fetches it by its source.
func (s *Stack) Archive() ([]byte, error) {
	if s.origin != nil {
		return nil, errors.New("a published stack is fetched by its source, not sent as files")
	}

	return packFiles(s.s.Root, localDirs(s.s), s.s.Dir)
}

// localDirs are the directories of a stack that are files of it: its own,
// those of its local modules and child modules, and those of its local parts
// with their modules. The modules and parts of a source (git, the global
// registry, built in) are not files of the stack: the server fetches them as
// the lock file pins them.
func localDirs(s *lang.Stack) []string {
	dirs := []string{s.Dir}

	for _, r := range s.Releases {
		if r.Module != nil && r.Address == nil {
			dirs = append(dirs, moduleDirs(r.Module)...)
		}
	}

	for _, p := range s.Parts {
		if p.Stack != nil && p.Address == nil {
			dirs = append(dirs, localDirs(p.Stack)...)
		}
	}

	return dirs
}

// Archive packs the files of a module loaded from files, as Stack.Archive
// packs a stack: every regular file of its directory and of the directories
// of its child modules, with a manifest that names its directory. A server
// loads it with Engine.LoadModuleFiles (design/rig-integration.md 4.6 of
// norca: a local module sent to a server).
func (m *Module) Archive() ([]byte, error) {
	if m.origin != nil {
		return nil, errors.New("a fetched module is installed by its source, not sent as files")
	}

	root, dirs := m.Files()

	return packFiles(root, dirs, m.mod.Dir)
}

// packFiles packs the regular files under dirs of root, and a manifest that
// names dir, into a gzip compressed tar.
func packFiles(root fs.FS, dirs []string, dir string) ([]byte, error) {
	files, err := stackFiles(root, dirs)
	if err != nil {
		return nil, err
	}

	manifest, err := json.Marshal(stackArchiveManifest{Dir: dir})
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	if err := targz.Close(tw, gz, writeArchiveFiles(tw, manifest, files)); err != nil {
		return nil, err
	}

	if buf.Len() > maxStackArchiveBytes {
		return nil, fmt.Errorf("the files are %d bytes compressed, more than %d", buf.Len(), maxStackArchiveBytes)
	}

	return buf.Bytes(), nil
}

// writeArchiveFiles writes the manifest and the files, by name, into tw.
func writeArchiveFiles(tw *tar.Writer, manifest []byte, files map[string][]byte) error {
	if err := writeArchiveFile(tw, stackManifest, manifest); err != nil {
		return err
	}

	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := writeArchiveFile(tw, name, files[name]); err != nil {
			return err
		}
	}

	return nil
}

// stackFiles reads the regular files under dirs of root, by their paths,
// without the files and directories whose name starts with a dot. The
// manifest of an archive has such a name, so no file can have its name.
// It stops at the first file past the bounds of a package in number or
// size, and names the largest files read.
func stackFiles(root fs.FS, dirs []string) (map[string][]byte, error) {
	files := map[string][]byte{}

	var total int64

	for _, dir := range dirs {
		err := fs.WalkDir(root, dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if p != dir && strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return fs.SkipDir
				}

				return nil
			}

			if d.IsDir() || !d.Type().IsRegular() || files[p] != nil {
				return nil
			}

			data, err := fs.ReadFile(root, p)
			if err != nil {
				return err
			}

			total += int64(len(data))
			files[p] = data

			switch {
			case len(files) > maxStackFiles:
				return fmt.Errorf("the files are more than %d, over the limit; the largest files: %s", maxStackFiles, largestFiles(files))
			case total > maxStackFilesBytes:
				return fmt.Errorf("the files are more than %d MiB, over the limit; the largest files: %s",
					maxStackFilesBytes>>20, largestFiles(files))
			}

			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	return files, nil
}

func writeArchiveFile(tw *tar.Writer, name string, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}

	_, err := tw.Write(data)

	return err
}

// LoadStackFiles loads a stack from the files a client packed with
// Stack.Archive, or from a Package. The files stay in memory; an entry that
// is not a regular file, whose name is not a valid path, or that is there
// twice (a file or a manifest) is refused, and the archive is bounded in
// size and number of files. The stack is then loaded as from a directory
// (LoadStack), so it reads nothing but these files. The manifest of a
// package (PackageManifestFile) is no file of the stack: the loaded stack
// keeps it (Stack.PackageManifest), and one of another format, or whose
// directories of sources are not paths of the package, is refused. A
// package is loaded as LoadPackage loads it.
func (e *Engine) LoadStackFiles(ctx context.Context, archive []byte) (_ *Stack, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.load_files", &retDiags)

	return e.loadStackFiles(ctx, archive, nil, false)
}

// LoadPackage loads a stack from a Package, as a host that did not resolve
// it evaluates it: an archive without PackageManifestFile is refused
// (IsNotPackage, ErrNotPackage). The modules and parts of sources of the
// package are fetched from it, by the source and version the lock files
// pin, from the directory the manifest records (PackageSource.Dir), with
// the signatures it records; never from the fetcher of the engine. A
// source the manifest does not list is an error "<source> <version> is not
// in the package". Nothing the manifest says is taken as it is:
//
//   - the tree digest of every source is computed again from its files and
//     must be the one the manifest and the lock file record;
//   - its signatures are verified against that digest, with the trust of
//     the stack and, when the fetcher of the engine is a PackageTrust, the
//     rules and the index of the host;
//   - every source is matched with the release or part of the loaded stack
//     that takes it, by the addresses and lock files of the stack, and the
//     manifest records no other;
//   - a local source, which nothing can sign, is refused where the trust of
//     its stack requires a signature.
//
// The stack has its sources as checked (Stack.CheckedSources).
func (e *Engine) LoadPackage(ctx context.Context, archive []byte) (_ *Stack, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.load_package", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.load_package")

	s, diags := e.loadStackFiles(ctx, archive, nil, true)
	span.End(ctx, diagsErr(diags))

	return s, diags
}

// FetchPackage fetches the newest version of a published stack that meets
// the constraint (FetchStack), packs it (PackageByName) and loads that
// package as LoadPackage does: a stack named by its address is evaluated
// as one sent as a package is. Its own files are vouched for by its
// signature, not refused as local sources; Stack.Origin is where it was
// fetched from.
func (e *Engine) FetchPackage(ctx context.Context, address, constraint string) (_ *Stack, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.fetch_package", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.fetch_package", "source", source.Redact(address), "version", constraint)

	s, diags := e.fetchPackage(ctx, address, constraint)
	span.End(ctx, diagsErr(diags))

	return s, diags
}

func (e *Engine) fetchPackage(ctx context.Context, address, constraint string) (*Stack, hcl.Diagnostics) {
	fetched, diags := e.fetchStack(ctx, address, constraint)
	if diags.HasErrors() {
		return nil, diags
	}

	p, moreDiags := packStack(fetched.s)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return nil, diags
	}

	s, moreDiags := e.loadStackFiles(ctx, p.Archive, fetched.origin, true)

	// The warnings of the fetch (advisories, an unsigned version) come
	// again from the load of the package: once is enough.
	for _, d := range moreDiags {
		if !slices.ContainsFunc(diags, func(o *hcl.Diagnostic) bool { return o.Summary == d.Summary && o.Detail == d.Detail }) {
			diags = append(diags, d)
		}
	}

	return s, diags
}

// loadStackFiles loads the stack of an archive; one of a package as
// LoadPackage does, origin being the published stack it was packed of (nil
// for one that was sent). An archive that is not a package is refused when
// pkgOnly is set, else loaded as the files it is.
func (e *Engine) loadStackFiles(ctx context.Context, archive []byte, origin *StackOrigin, pkgOnly bool) (*Stack, hcl.Diagnostics) {
	files, dir, pkg, err := readStackArchive(archive)
	if err != nil {
		return nil, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Invalid files of a stack", Detail: err.Error() + "."}}
	}

	if pkg == nil {
		if pkgOnly {
			return nil, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Not a package", Detail: ErrNotPackage.Error() + ".", Extra: notPackage{}}}
		}

		return e.LoadStack(ctx, files, dir)
	}

	// The sources of a package come from its files, never from elsewhere;
	// the host still says what it asks of them.
	trust, _ := e.fetcher.(PackageTrust)

	pe := *e
	pe.pkg = newPackageFetcher(files, pkg, trust)
	pe.fetcher = pe.pkg

	s, diags := pe.LoadStack(ctx, files, dir)
	if s == nil {
		return nil, diags
	}

	s.pkg = pkg

	if diags.HasErrors() {
		return s, diags
	}

	checked, err := pe.checkPackage(ctx, s.s, pkg, origin)
	if err != nil {
		return s, append(diags, errorDiags("Package refused", err)...)
	}

	s.checked, s.origin = checked, origin

	return s, diags
}

// PackageManifest is the manifest of the package the stack was loaded from
// (LoadStackFiles); nil for a stack loaded otherwise, or from files without
// one.
func (s *Stack) PackageManifest() *PackageManifest {
	if s.pkg == nil {
		return nil
	}

	return s.pkg.clone()
}

// LoadModuleFiles loads a module from the files a client packed with
// Module.Archive, bounded and checked as LoadStackFiles does; it reads
// nothing but these files.
func (e *Engine) LoadModuleFiles(ctx context.Context, archive []byte) (_ *Module, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "module.load_files", &retDiags)

	files, dir, _, err := readStackArchive(archive)
	if err != nil {
		return nil, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Invalid files of a module", Detail: err.Error() + "."}}
	}

	return e.LoadModuleAt(ctx, files, dir)
}

// stackArchive is what an archive of a stack holds besides its files.
type stackArchive struct {
	manifest *stackArchiveManifest
	pkg      *PackageManifest
}

// readStackArchive reads the files of an archive of a stack, the directory
// of the stack in them and the manifest of a package, nil when the archive
// has none.
func readStackArchive(archive []byte) (fstest.MapFS, string, *PackageManifest, error) {
	if len(archive) > maxStackArchiveBytes {
		return nil, "", nil, fmt.Errorf("the archive is %d bytes, more than %d", len(archive), maxStackArchiveBytes)
	}

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, "", nil, err
	}
	defer gz.Close() //nolint:errcheck // read only

	tr := tar.NewReader(io.LimitReader(gz, maxStackFilesBytes+1))
	files := fstest.MapFS{}

	var read stackArchive

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, "", nil, err
		}

		if err := readStackEntry(tr, h, files, &read); err != nil {
			return nil, "", nil, err
		}
	}

	if read.manifest == nil || !fs.ValidPath(read.manifest.Dir) {
		return nil, "", nil, errors.New("the archive names no directory of a stack")
	}

	if err := checkArchiveTree(files); err != nil {
		return nil, "", nil, err
	}

	return files, path.Clean(read.manifest.Dir), read.pkg, nil
}

// checkArchiveTree refuses an entry under a name that is a file (one of
// files, or a manifest): files would have the name as a file, so a walk
// would not see what is under it while an open by its name would.
func checkArchiveTree(files fstest.MapFS) error {
	for _, name := range slices.Sorted(maps.Keys(files)) {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if files[dir] != nil || dir == stackManifest || dir == PackageManifestFile {
				return fmt.Errorf("the entry %q is under %q, which is a file", name, dir)
			}
		}
	}

	return nil
}

// readStackEntry reads one entry of an archive of a stack into files, or
// into read when it is a manifest. As a file is, a manifest is there once.
func readStackEntry(tr *tar.Reader, h *tar.Header, files fstest.MapFS, read *stackArchive) error {
	if err := targz.CheckEntry(h); err != nil {
		return err
	}

	if h.Typeflag != tar.TypeReg || !fs.ValidPath(h.Name) || files[h.Name] != nil {
		return fmt.Errorf("the entry %q is not a file of a stack", h.Name)
	}

	data, err := io.ReadAll(tr)
	if err != nil {
		return err
	}

	switch h.Name {
	case stackManifest:
		if read.manifest != nil {
			return errors.New("the archive has more than one manifest")
		}

		read.manifest = &stackArchiveManifest{}
		if err := json.Unmarshal(data, read.manifest); err != nil {
			return fmt.Errorf("the manifest: %w", err)
		}
	case PackageManifestFile:
		if read.pkg != nil {
			return fmt.Errorf("the archive has more than one %s", PackageManifestFile)
		}

		pkg, err := readPackageManifest(data)
		if err != nil {
			return err
		}

		read.pkg = pkg
	default:
		// The manifests are no files of the stack: they do not count.
		if len(files) >= maxStackFiles {
			return fmt.Errorf("more than %d files", maxStackFiles)
		}

		files[h.Name] = &fstest.MapFile{Data: data, Mode: 0o644}
	}

	return nil
}

// readPackageManifest reads the manifest of a package: of PackageFormat,
// with signatures that read as signatures.
func readPackageManifest(data []byte) (*PackageManifest, error) {
	var pkg PackageManifest
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, fmt.Errorf("%s: %w", PackageManifestFile, err)
	}

	if pkg.Format != PackageFormat {
		return nil, fmt.Errorf("%s is of the format %q, not %q", PackageManifestFile, pkg.Format, PackageFormat)
	}

	seen := map[packageKey]PackageSource{}

	for _, ps := range pkg.Sources {
		if _, err := decodeSignatures(ps); err != nil {
			return nil, fmt.Errorf("%s: %w", PackageManifestFile, err)
		}

		if err := checkPackageSource(ps, seen); err != nil {
			return nil, fmt.Errorf("%s: %w", PackageManifestFile, err)
		}
	}

	return &pkg, nil
}

// checkPackageSource checks the source ps of a manifest against its
// address, which the servers trust: its kind is the one of its address (a
// git module is no module of a registry); its directory is
// <modules or parts dir>/<slug> of it, or none for a local path; and a
// source and version in a directory of the package that the manifest names
// again is the same content, as packing refuses two (several releases may
// take one source). seen are the sources before it.
func checkPackageSource(ps PackageSource, seen map[packageKey]PackageSource) error {
	name := source.Redact(ps.Source) + " " + ps.Version

	kind, dir, err := manifestKind(ps)
	if err != nil {
		return fmt.Errorf("the source %s: %w", name, err)
	}

	if ps.Kind != kind {
		return fmt.Errorf("%s is of the kind %s by its address, not %s", name, kind, ps.Kind)
	}

	if ps.Dir != dir {
		return fmt.Errorf("the directory of %s in the package is %q by its address, not %q", name, dir, ps.Dir)
	}

	// Only a source in a directory of the package is fetched by its source
	// and version: local paths of two stacks (./modules/app of the stack
	// and of a part) are two directories of files, not one source.
	if ps.Dir == "" {
		return nil
	}

	key := packageKey{source: ps.Source, version: ps.Version}
	if other, ok := seen[key]; ok && !sameContent(other, ps) {
		return twoContents(ps)
	}

	seen[key] = ps

	return nil
}

// sameContent reports two sources of a manifest of one content: the same
// kind, digest, signatures and directory.
func sameContent(a, b PackageSource) bool {
	return a.Kind == b.Kind && a.Digest == b.Digest && a.Dir == b.Dir && slices.Equal(a.Signatures, b.Signatures)
}
