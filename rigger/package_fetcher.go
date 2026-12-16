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

// PackageTrust is a fetcher whose host has rules of its own for the sources
// of a package, which it did not fetch: what it would ask of a source it
// fetched itself. LoadStackFiles asks the fetcher of the engine for them
// when it implements PackageTrust, for every source of the package, and
// takes the content only as it would take it fetched.
type PackageTrust interface {
	// PackageTrust returns the rules of the host for the source and version
	// of req. An error refuses the source.
	PackageTrust(ctx context.Context, req source.Request) (SourceTrust, error)
}

// SourceTrust is what a host asks of a source of a package, and what it
// knows of it.
type SourceTrust struct {
	// TrustedKeys are the rules of the host for the source, as
	// source.Fetched.TrustedKeys: a signature by a key of each.
	TrustedKeys [][]string
	// Listing is what an index of the host lists of the version, as
	// source.Fetched.Listing; nil when none lists it.
	Listing *source.Listing
	// Registry is set for a source of a registry the host knows and
	// vouches for: the global registry, or a repository the host has as a
	// registry, whose content its keys or its own copy (Copy) check. Only
	// such a source is of a registry (SourceRegistry, SourcePublished for a
	// part) in Stack.CheckedSources; another one of a git repository is of
	// SourceGit, whatever registry block of the stack names it.
	Registry bool
	// Copy is the content of the source as the host has it, at the commit
	// the lock file records; nil when the host has no copy to check it by.
	// Files of the package of another digest are refused.
	Copy *SourceCopy
}

// SourceCopy is a copy of a source a host has: the commit it is of and its
// tree digest.
type SourceCopy struct {
	Commit string
	Digest string
}

// packageFetcher fetches the modules and parts of a package from the files
// of the package: a source by its source and version, from the directory
// the manifest records for it. It never reaches a network or a disk.
//
// A packageFetcher serves one load, which fetches one source at a time.
type packageFetcher struct {
	files   fstest.MapFS
	sources map[packageKey]PackageSource
	// trust is the host's, nil without rules of a host.
	trust PackageTrust
	// registered are the sources fetched that the host has as of a
	// registry it knows (SourceTrust.Registry).
	registered map[packageKey]bool
	// copies are the copies the host has of the sources fetched
	// (SourceTrust.Copy).
	copies map[packageKey]*SourceCopy
}

var _ source.Fetcher = (*packageFetcher)(nil)

// newPackageFetcher is the fetcher of the sources of the manifest m, whose
// files are files, with the rules of the host trust (nil for none).
func newPackageFetcher(files fstest.MapFS, m *PackageManifest, trust PackageTrust) *packageFetcher {
	f := &packageFetcher{files: files, sources: map[packageKey]PackageSource{}, trust: trust, registered: map[packageKey]bool{}, copies: map[packageKey]*SourceCopy{}}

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

// packageDigestError is the error of the files of a source of a package
// whose tree digest is not the one its manifest records, or, with copyAt,
// not the one of the copy of the host at that commit (SourceTrust.Copy).
// The load names the release or part with it.
type packageDigestError struct{ name, version, copyAt string }

func (e *packageDigestError) Error() string {
	if e.copyAt != "" {
		return fmt.Sprintf("the files of %s %s differ from the registry's copy at %s", e.name, e.version, e.copyAt)
	}

	return fmt.Sprintf("the files of %s %s do not match the digest the package records", e.name, e.version)
}

// sourceName names a source in a message: a module or stack of the global
// registry as global/<namespace>/<name>, as the registry and module of an
// install name it; any other by its address, without credentials.
func sourceName(req source.Request) string {
	if req.Kind == source.KindGlobal {
		return "global/" + source.Redact(req.Source)
	}

	return source.Redact(req.Source)
}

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
// reads them (sign.ReadSignatures); a local source (dir://) without them,
// as nothing signs it. The rules of the host for the source come with
// them.
func (f *packageFetcher) Fetch(ctx context.Context, req source.Request) (source.Fetched, error) {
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

	if ps.Kind != SourceLocal {
		for i, text := range ps.Signatures {
			name := path.Join(dir, sign.SignatureDir, fmt.Sprintf("%02d.json", i))
			files[name] = &fstest.MapFile{Data: []byte(text), Mode: 0o644}
		}
	}

	fetched := source.Fetched{
		FS:  files,
		Dir: dir,
		Origin: source.Origin{
			Source: req.Source, Version: req.Version, Ref: req.Ref, Commit: req.Commit, Repository: req.Repository,
		},
	}

	if f.trust != nil {
		t, err := f.trust.PackageTrust(ctx, req)
		if err != nil {
			return source.Fetched{}, err
		}

		fetched.TrustedKeys, fetched.Listing = t.TrustedKeys, t.Listing
		key := packageKey{source: req.Source, version: req.Version}
		f.registered[key], f.copies[key] = t.Registry, t.Copy
	}

	return fetched, nil
}

// kind is the kind of the source ps of the loaded stack as the host has
// it. Without a host it is the kind of its address. With one, a source of
// a git repository or of a registry is of a registry (SourceRegistry, a part
// SourcePublished) only when the host knows the registry, else of
// SourceGit: a registry block of a stack may name any repository.
func (f *packageFetcher) kind(ps PackageSource) string {
	if f.trust == nil {
		return ps.Kind
	}

	switch ps.Kind {
	case SourceRegistry, SourcePublished, SourceGit:
	default:
		return ps.Kind
	}

	switch {
	case !f.registered[packageKey{source: ps.Source, version: ps.Version}]:
		return SourceGit
	case isPartSource(ps):
		return SourcePublished
	default:
		return SourceRegistry
	}
}

// checkDigest checks the tree digest of what was fetched for req, as the
// engine computed it of the files, against the digest the manifest records
// for the source, and against the copy of the host when it has one. Any
// digest passes for a load that is not of a package (a nil fetcher).
func (f *packageFetcher) checkDigest(req source.Request, digest string) error {
	if f == nil {
		return nil
	}

	ps, ok := f.sources[packageKey{source: req.Source, version: req.Version}]
	if !ok {
		return &notInPackageError{source: req.Source, version: req.Version}
	}

	if ps.Digest != digest {
		return &packageDigestError{name: sourceName(req), version: req.Version}
	}

	if c := f.copies[packageKey{source: req.Source, version: req.Version}]; c != nil && c.Digest != digest {
		return &packageDigestError{name: sourceName(req), version: req.Version, copyAt: c.Commit}
	}

	return nil
}
