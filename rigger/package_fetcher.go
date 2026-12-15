// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger/sign"
	"github.com/bacanoo-io/norca/rigger/source"
)

// packageFetcher fetches the modules and parts of a package from the files
// of the package: a source by its source and version, from the directory
// the manifest records for it. It never reaches a network or a disk.
type packageFetcher struct {
	files   fstest.MapFS
	sources map[packageKey]PackageSource
}

var _ source.Fetcher = (*packageFetcher)(nil)

// newPackageFetcher is the fetcher of the sources of the manifest m, whose
// files are files.
func newPackageFetcher(files fstest.MapFS, m *PackageManifest) *packageFetcher {
	f := &packageFetcher{files: files, sources: map[packageKey]PackageSource{}}

	for _, ps := range m.Sources {
		key := packageKey{source: ps.Source, version: ps.Version}
		if _, ok := f.sources[key]; ps.Dir != "" && !ok {
			f.sources[key] = ps
		}
	}

	return f
}

// notInPackageError is the error of a source the package does not hold. It
// matches fs.ErrNotExist, as the Fetcher contract asks.
type notInPackageError struct{ source, version string }

func (e *notInPackageError) Error() string {
	return fmt.Sprintf("%s %s is not in the package", source.Redact(e.source), e.version)
}

func (e *notInPackageError) Unwrap() error { return fs.ErrNotExist }

// Versions returns the versions of the source of req the package holds.
func (f *packageFetcher) Versions(_ context.Context, req source.Request) ([]source.Available, error) {
	var out []source.Available

	for key := range f.sources {
		if key.source == req.Source {
			out = append(out, source.Available{Version: key.version})
		}
	}

	if len(out) == 0 {
		return nil, &notInPackageError{source: req.Source, version: req.Version}
	}

	slices.SortFunc(out, func(a, b source.Available) int { return strings.Compare(a.Version, b.Version) })

	return out, nil
}

// Fetch returns the files of the source and version of req as the package
// holds them, at their paths in what was fetched, with the signatures of
// the manifest in the signature directory of req.Path, where the engine
// reads them (sign.ReadSignatures).
func (f *packageFetcher) Fetch(_ context.Context, req source.Request) (source.Fetched, error) {
	ps, ok := f.sources[packageKey{source: req.Source, version: req.Version}]
	if !ok {
		return source.Fetched{}, &notInPackageError{source: req.Source, version: req.Version}
	}

	dir := path.Clean(req.Path)
	if !fs.ValidPath(dir) {
		return source.Fetched{}, fmt.Errorf("%s %s: the directory %q is no path of the package", source.Redact(req.Source), req.Version, req.Path)
	}

	files := fstest.MapFS{}
	prefix := ps.Dir + "/"

	for name, file := range f.files {
		if rel, ok := strings.CutPrefix(name, prefix); ok {
			files[rel] = file
		}
	}

	for i, text := range ps.Signatures {
		name := path.Join(dir, sign.SignatureDir, fmt.Sprintf("%02d.json", i))
		files[name] = &fstest.MapFile{Data: []byte(text), Mode: 0o644}
	}

	return source.Fetched{
		FS:  files,
		Dir: dir,
		Origin: source.Origin{
			Source: req.Source, Version: req.Version, Ref: req.Ref, Commit: req.Commit, Repository: req.Repository,
		},
	}, nil
}
