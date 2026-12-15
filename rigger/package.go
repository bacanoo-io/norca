// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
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
)

// Package is a stack as it travels to the servers: one archive with the
// files of the stack and of every module and part it uses, and the manifest
// of those sources. LoadStackFiles loads it.
type Package struct {
	// Archive is a gzip compressed tar: the files of the stack directory
	// and of its local modules and parts, its modules and parts of sources
	// vendored as rigger stack vendor writes them (vendor/modules/<slug>/,
	// parts/<part>/), no lock file, and PackageManifestFile at its root.
	// The same stack gives the same bytes.
	Archive  []byte
	Manifest PackageManifest
}

// packageEpoch is the time of every entry of the archive of a package.
var packageEpoch = time.Unix(0, 0).UTC()

// The largest files a refusal of a package too large names.
const largestFilesShown = 5

// Package packs the stack in the directory dir of root. The stack is
// loaded as LoadStack does, its lock file resolving and fetching the
// modules and parts of sources, which are vendored as VendorStack vendors
// them; unlike VendorStack, the local modules and parts of the stack may
// lie outside its directory (../modules/x, a part ../../fleet): the archive
// holds the directory that holds them all, with the stack in it. A
// published stack keeps its metadata.hcl, and its modules of sources go into
// modules/vendor/<slug>/, since a published stack carries its own modules
// in modules/. The archive and its uncompressed files are bounded as
// LoadStackFiles bounds them; a package over a bound is refused with the
// largest files. With errors in the diagnostics the package is nil.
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

// packStack packs the loaded and resolved stack s.
func packStack(s *lang.Stack) (*Package, hcl.Diagnostics) {
	dirs := localDirs(s)
	base := commonDir(dirs)

	modulesDir := vendorModulesDir
	if s.Metadata != nil {
		modulesDir = partVendorDir
	}

	v := &vendoring{files: map[string][]byte{}, dir: relDir(base, s.Dir)}

	if diags := v.vendor(s, base, dirs, modulesDir); diags.HasErrors() {
		return nil, diags
	}

	if _, ok := v.files[PackageManifestFile]; ok {
		return nil, errorDiags("Stack not packed", fmt.Errorf(
			"the package would have the file %s of the stack at its root, where its manifest lies; rename the file", PackageManifestFile))
	}

	sources, err := manifestSources(s)
	if err != nil {
		return nil, errorDiags("Stack not packed", err)
	}

	manifest := PackageManifest{Format: PackageFormat, Stack: s.Rigger.Name, Sources: sources}

	archive, err := packArchive(v.files, v.dir, manifest)
	if err != nil {
		return nil, errorDiags("Stack not packed", err)
	}

	return &Package{Archive: archive, Manifest: manifest}, nil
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
