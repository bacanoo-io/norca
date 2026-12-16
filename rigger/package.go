// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/internal/targz"
	"github.com/bacanoo-io/norca/rigger/oplog"
	"github.com/bacanoo-io/norca/rigger/source"
)

// Package is a stack as it travels to the servers: one archive with the
// files of the stack and of every module and part it uses, and the manifest
// of those sources. LoadStackFiles loads it.
type Package struct {
	// Archive is a gzip compressed tar: the files of the stack directory,
	// its lock file included, and of its local modules and parts, as they
	// are; every module and part of a source as it was fetched, in its own
	// directory (PackageSource.Dir); and PackageManifestFile at its root.
	// No source of a block is rewritten. The same stack gives the same
	// bytes.
	Archive  []byte
	Manifest PackageManifest
}

// Digest is the digest of the package: "sha256:" and the hexadecimal SHA-256
// of its archive. The same stack has the same digest, so the servers tell
// by it whether a stack differs from the one they applied last.
func (p *Package) Digest() string {
	return PackageDigest(p.Archive)
}

// PackageDigest is the digest of a package of the archive (Package.Digest),
// for a host that has only the archive, as the servers have it.
func PackageDigest(archive []byte) string {
	sum := sha256.Sum256(archive)

	return "sha256:" + hex.EncodeToString(sum[:])
}

// packageEpoch is the time of every entry of the archive of a package.
var packageEpoch = time.Unix(0, 0).UTC()

// The largest files a refusal of a package too large names.
const largestFilesShown = 5

// Package packs the stack in the directory dir of root. The stack is
// loaded as LoadStack does, its lock file resolving and fetching the
// modules and parts of sources. The local modules and parts of the stack
// may lie outside its directory (../modules/x, a part ../../fleet): the
// archive holds the directory that holds them all, with the stack in it.
// Each module or part of a source (git, OCI, a registry, a published
// stack, dir://) is packed once per source and version, verbatim: the files
// of what was fetched at their paths in it, hidden files left out, in
// .rigger-sources/modules/<slug>/ or .rigger-sources/parts/<slug>/ of the
// archive, <slug> being <source>@<version> with every character outside
// [A-Za-z0-9._-] written as _. The manifest records that directory, the
// tree digest and the signatures of each; LoadStackFiles fetches the
// sources from there. The archive and its uncompressed files are bounded
// as LoadStackFiles bounds them; a package over a bound is refused with
// the largest files. With errors in the diagnostics the package is nil.
func (e *Engine) Package(ctx context.Context, root fs.FS, dir string) (_ *Package, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.package", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.package", "dir", dir)

	p, diags := e.pack(ctx, root, dir)
	span.End(ctx, diagsErr(diags))

	return p, diags
}

func (e *Engine) pack(ctx context.Context, root fs.FS, dir string) (*Package, hcl.Diagnostics) {
	s, diags := lang.LoadStack(ctx, root, dir, e.langLimits())
	if diags.HasErrors() {
		return nil, diags
	}

	if diags = append(diags, e.resolveLocked(ctx, s)...); diags.HasErrors() {
		return nil, diags
	}

	p, moreDiags := packStack(s)

	return p, append(diags, moreDiags...)
}

// Package packs the stack as Engine.Package packs its directory: s must be
// loaded with its sources (LoadStack, FetchStack), not only read
// (ReadStack). With errors in the diagnostics the package is nil.
func (s *Stack) Package() (*Package, hcl.Diagnostics) {
	return packStack(s.s)
}

// The directories of a package that hold its sources as they were
// fetched. They are hidden: no file of a stack lies there (stackFiles), and
// no digest of a stack or module covers them.
const (
	packageModulesDir = ".rigger-sources/modules"
	packagePartsDir   = ".rigger-sources/parts"
)

// packStack packs the loaded and resolved stack s.
func packStack(s *lang.Stack) (*Package, hcl.Diagnostics) {
	dirs := localDirs(s)
	base := commonDir(dirs)

	local, err := stackFiles(s.Root, dirs)
	if err != nil {
		return nil, errorDiags("Stack not packed", err)
	}

	p := &packing{files: make(map[string][]byte, len(local)), dirs: map[packageKey]packedSource{}, taken: map[string]packageKey{}}

	for name, data := range local {
		p.files[relDir(base, name)] = data
	}

	if _, ok := p.files[PackageManifestFile]; ok {
		return nil, errorDiags("Stack not packed", fmt.Errorf(
			"the package would have the file %s of the stack at its root, where its manifest lies; rename the file", PackageManifestFile))
	}

	if err := p.stack(s); err != nil {
		return nil, errorDiags("Stack not packed", err)
	}

	manifest := PackageManifest{Format: PackageFormat, Stack: s.Rigger.Name, Sources: p.sources}

	archive, err := packArchive(p.files, relDir(base, s.Dir), manifest)
	if err != nil {
		return nil, errorDiags("Stack not packed", err)
	}

	return &Package{Archive: archive, Manifest: manifest}, nil
}

// packing is a package being packed.
type packing struct {
	files   map[string][]byte
	sources []PackageSource
	// dirs are the sources packed, by source and version; taken the
	// directories they took.
	dirs  map[packageKey]packedSource
	taken map[string]packageKey
}

// packageKey names a version of a source.
type packageKey struct{ source, version string }

// packedSource is where a source was packed, its digest and its
// signatures.
type packedSource struct {
	dir, digest string
	signatures  []string
}

// stack adds the sources of the stack s: its modules, then each part
// followed by the modules of its own stack.
func (p *packing) stack(s *lang.Stack) error {
	if err := p.releases(s, "", ""); err != nil {
		return err
	}

	for _, part := range s.Parts {
		ps, err := partSource(part)
		if err != nil {
			return err
		}

		if part.Address != nil {
			if ps.Dir, err = p.source(ps, part.Stack.Root, localDirs(part.Stack), packagePartsDir); err != nil {
				return err
			}
		}

		p.sources = append(p.sources, ps)

		if err := p.releases(part.Stack, part.Name+"-", part.Name); err != nil {
			return err
		}
	}

	return nil
}

// releases adds the modules of the releases of the stack s; prefix goes
// before the names of the releases, part names the part s is of.
func (p *packing) releases(s *lang.Stack, prefix, part string) error {
	for _, r := range s.Releases {
		ps, err := releaseSource(r, prefix+r.Name, part)
		if err != nil {
			return err
		}

		if r.Address != nil {
			if ps.Dir, err = p.source(ps, r.Module.Root, moduleDirs(r.Module), packageModulesDir); err != nil {
				return err
			}
		}

		p.sources = append(p.sources, ps)
	}

	return nil
}

// source packs the files under dirs of root, the fetched content of ps,
// into base/<slug>/ at their paths, once for a source and version, and
// returns that directory. One source and version of two contents (another
// digest or other signatures), and two
// sources of one slug, are refused: the package fetcher finds a source by
// its source and version, and by its directory.
func (p *packing) source(ps PackageSource, root fs.FS, dirs []string, base string) (string, error) {
	key := packageKey{source: ps.Source, version: ps.Version}

	if done, ok := p.dirs[key]; ok {
		// As the loader checks the manifest (checkPackageSource).
		if done.digest != ps.Digest || !slices.Equal(done.signatures, ps.Signatures) {
			return "", twoContents(ps)
		}

		return done.dir, nil
	}

	dir := path.Join(base, vendorSlug(ps.Source, ps.Version))
	if other, ok := p.taken[dir]; ok {
		return "", fmt.Errorf("%s %s and %s %s would both be packed into %s: the names of their directories are the same, "+
			"as every character outside [A-Za-z0-9._-] of a source becomes _", source.Redact(other.source), other.version,
			source.Redact(ps.Source), ps.Version, dir)
	}

	files, err := stackFiles(root, dirs)
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", source.Redact(ps.Source), ps.Version, err)
	}

	for name, data := range files {
		p.files[path.Join(dir, name)] = data
	}

	p.dirs[key] = packedSource{dir: dir, digest: ps.Digest, signatures: ps.Signatures}
	p.taken[dir] = key

	return dir, nil
}

// commonDir is the deepest directory that holds every one of dirs, clean
// paths of one root.
func commonDir(dirs []string) string {
	common := strings.Split(path.Clean(dirs[0]), "/")

	for _, d := range dirs[1:] {
		parts := strings.Split(path.Clean(d), "/")

		n := 0
		for n < len(common) && n < len(parts) && common[n] == parts[n] {
			n++
		}

		common = common[:n]
	}

	if len(common) == 0 || common[0] == "." {
		return "."
	}

	return path.Join(common...)
}

// relDir is the directory dir as named from base, which holds it.
func relDir(base, dir string) string {
	if base == "." {
		return path.Clean(dir)
	}

	return cmp.Or(strings.TrimPrefix(strings.TrimPrefix(path.Clean(dir), base), "/"), ".")
}

// packArchive packs files, the manifest that names the directory of the
// stack dir and the package manifest into a gzip compressed tar, the same
// bytes for the same input: the entries sorted by name, every one a file of
// mode 0644 of no owner at packageEpoch, and a gzip header with no name and
// no time. It is refused over the bounds of LoadStackFiles.
func packArchive(files map[string][]byte, dir string, manifest PackageManifest) ([]byte, error) {
	if len(files) > maxStackFiles {
		return nil, fmt.Errorf("the package has %d files, over the limit of %d; the largest files: %s",
			len(files), maxStackFiles, largestFiles(files))
	}

	stackJSON, err := json.Marshal(stackArchiveManifest{Dir: dir})
	if err != nil {
		return nil, err
	}

	packageJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}

	entries := maps.Clone(files)
	entries[stackManifest] = stackJSON

	packageJSON = append(packageJSON, '\n')
	entries[PackageManifestFile] = packageJSON

	var (
		buf  bytes.Buffer
		size countingWriter
	)

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(io.MultiWriter(gz, &size))

	if err := targz.Close(tw, gz, writePackageEntries(tw, entries)); err != nil {
		return nil, err
	}

	switch {
	case size.n > maxStackFilesBytes:
		return nil, tooLarge(size.n, "uncompressed", maxStackFilesBytes, files)
	case buf.Len() > maxStackArchiveBytes:
		return nil, tooLarge(int64(buf.Len()), "compressed", maxStackArchiveBytes, files)
	}

	return buf.Bytes(), nil
}

// writePackageEntries writes the entries into tw, sorted by name.
func writePackageEntries(tw *tar.Writer, entries map[string][]byte) error {
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		data := entries[name]

		h := &tar.Header{
			Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg,
			ModTime: packageEpoch,
		}

		if err := tw.WriteHeader(h); err != nil {
			return err
		}

		if _, err := tw.Write(data); err != nil {
			return err
		}
	}

	return nil
}

// countingWriter counts the bytes written to it.
type countingWriter struct{ n int64 }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))

	return len(p), nil
}

// tooLarge is the refusal of a package of size bytes over limit, which is
// of the package what says (compressed or uncompressed).
func tooLarge(size int64, what string, limit int64, files map[string][]byte) error {
	return fmt.Errorf("the package is %.1f MiB %s, over the limit of %d MiB; the largest files: %s",
		float64(size)/(1<<20), what, limit>>20, largestFiles(files))
}

// largestFiles names the largest files, at most largestFilesShown, the
// largest first, with their sizes.
func largestFiles(files map[string][]byte) string {
	names := slices.SortedFunc(maps.Keys(files), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(files[b]), len(files[a])), strings.Compare(a, b))
	})

	shown := make([]string, 0, largestFilesShown)
	for _, name := range names[:min(len(names), largestFilesShown)] {
		shown = append(shown, fmt.Sprintf("%s (%s)", name, sizeText(len(files[name]))))
	}

	return strings.Join(shown, ", ")
}

// sizeText is a size for a person: in MiB, KiB or bytes.
func sizeText(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
