// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	git "github.com/go-git/go-git/v5"

	"github.com/bacanoo-io/norca/rigger/index"
	"github.com/bacanoo-io/norca/rigger/source"
)

// DefaultGlobalRegistry is the address of the global registry (design
// 7.3), the default registry of Rigger.
const DefaultGlobalRegistry = "github.com/bacanoo-io/norca-global-registry"

// SetGlobalRegistry sets the address of the global registry: a git address,
// or the absolute path of a local directory, read as it is (a checkout, a registry of the same
// shape an organization runs for itself).
func (f *Fetcher) SetGlobalRegistry(address string) {
	f.indexMu.Lock()
	defer f.indexMu.Unlock()

	f.global, f.index = address, nil
}

// GlobalRegistry returns the address of the global registry the fetcher
// reads: DefaultGlobalRegistry unless SetGlobalRegistry set another.
func (f *Fetcher) GlobalRegistry() string {
	f.indexMu.Lock()
	defer f.indexMu.Unlock()

	return f.global
}

// GlobalDirectory reports whether the address of a global registry is a
// directory, read as it is: the absolute path of one. Any other address is
// a git repository, read at the commit of its default branch.
func GlobalDirectory(address string) bool {
	info, err := os.Stat(address)

	return err == nil && info.IsDir() && filepath.IsAbs(address)
}

// globalIndex is the files of the global registry.
type globalIndex struct {
	fsys       fs.FS
	advisories *index.Advisories
	// tree is the directory of the tree of the index in the cache, "" for
	// a registry read from a directory.
	tree string
}

// use records that the tree of the index is in use now: a run reads it as
// long as it runs, and the trees not used for unusedIndexAge are pruned.
func (idx *globalIndex) use() {
	if idx.tree != "" {
		useIndexTree(idx.tree, time.Now())
	}
}

// ErrBlocked is the error of a version the global registry blocks.
var ErrBlocked = errors.New("blocked by the global registry")

// readIndex returns the files of the global registry: a directory as it is,
// else the tree of the default branch of its mirror in the cache, fetched
// once per run. When the repository can't be reached (unreachable), the
// mirror of an earlier run serves: entries are never changed, only
// advisories may be missing.
func (f *Fetcher) readIndex(ctx context.Context) (*globalIndex, error) {
	idx, global := f.currentIndex()
	if idx != nil {
		idx.use()

		return idx, nil
	}

	// One reader fetches the registry; the others wait for it, each no
	// longer than its context, and find the index read.
	unlock, err := f.indexLoad.lock(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("the global registry %s: %w", source.Redact(global), err)
	}
	defer unlock()

	if idx, global = f.currentIndex(); idx != nil {
		idx.use()

		return idx, nil
	}

	fsys, tree, err := f.indexFS(ctx, global)
	if err != nil {
		return nil, fmt.Errorf("the global registry %s: %w", source.Redact(global), err)
	}

	adv, err := index.ReadAdvisories(fsys)
	if err != nil {
		return nil, fmt.Errorf("the global registry %s: %w", source.Redact(global), err)
	}

	idx = &globalIndex{fsys: fsys, advisories: adv, tree: tree}

	f.indexMu.Lock()
	defer f.indexMu.Unlock()

	// The index of an address that was changed meanwhile serves this
	// caller, who asked before the change, and is not kept.
	if f.global == global {
		f.index = idx
	}

	return idx, nil
}

// currentIndex returns the index the fetcher keeps, nil when it has read
// none, and the address of the registry.
func (f *Fetcher) currentIndex() (*globalIndex, string) {
	f.indexMu.Lock()
	defer f.indexMu.Unlock()

	return f.index, f.global
}

// indexFS returns the files of the global registry at an address, and the
// directory of their tree in the cache ("" for a directory).
func (f *Fetcher) indexFS(ctx context.Context, global string) (fs.FS, string, error) {
	if GlobalDirectory(global) {
		return os.DirFS(global), "", nil
	}

	r, err := f.openRepo(ctx, global)
	if err != nil {
		// Without a network the mirror of an earlier run serves; a
		// registry that refuses, or a request that ended, is not answered
		// from it.
		if !unreachable(ctx, err) {
			return nil, "", err
		}

		cached, openErr := git.PlainOpen(f.mirrorDir(global))
		if openErr != nil {
			return nil, "", err
		}

		r = cached
	}

	commit, err := headCommit(r)
	if err != nil {
		return nil, "", err
	}

	tree := filepath.Join(f.indexDir(), commit)
	now := time.Now()

	fsys, ok := f.cachedFS(tree)
	if !ok {
		if err := f.extract(r, commit, tree); err != nil {
			return nil, "", err
		}

		fsys = TreeFS(tree)

		// A new commit of the index: the trees of the others go, but those
		// a run may still read.
		f.pruneIndex(commit, now, false)
	}

	useIndexTree(tree, now)

	return fsys, tree, nil
}

// entryKind is the kind of the entry of a request.
func entryKind(req source.Request) index.Kind {
	if req.Stack {
		return index.KindStack
	}

	return index.KindModule
}

// globalVersions lists the versions the entry of a module lists, but the
// blocked ones.
func (f *Fetcher) globalVersions(ctx context.Context, req source.Request) ([]source.Available, error) {
	idx, err := f.readIndex(ctx)
	if err != nil {
		return nil, err
	}

	kind := entryKind(req)

	entry, err := index.ReadEntry(idx.fsys, kind, req.Namespace, req.Name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("the global registry lists no %s %s/%s: %w", kind, req.Namespace, req.Name, err)
	}

	if err != nil {
		return nil, err
	}

	var out []source.Available

	for _, v := range entry.Versions {
		if _, blocked := idx.advisories.Blocked(kind, req.Namespace, req.Name, v.Version); blocked {
			continue
		}

		out = append(out, source.Available{Version: v.Version, Ref: v.Tag, Commit: v.Commit})
	}

	return out, nil
}

// globalFetch fetches a listed version from the repository of its author,
// at the commit the entry records, with the listing the engine checks it
// by. On a machine without a network (design 7.3: the registry can't be
// reached and the cache has no mirror of it) a version the lock file
// records is fetched as the git source it is (from a tree in the cache or a
// bundle), without the listing. A registry that was reached and can't be
// read says nothing of the version, also not that it is blocked: that is an
// error, not a reason to fetch without the listing.
func (f *Fetcher) globalFetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	idx, err := f.readIndex(ctx)
	if err != nil {
		return f.fetchWithoutIndex(ctx, req, err)
	}

	kind := entryKind(req)

	entry, err := index.ReadEntry(idx.fsys, kind, req.Namespace, req.Name)
	if err != nil {
		return source.Fetched{}, err
	}

	v := entry.Version(req.Version)
	if v == nil {
		return source.Fetched{}, fmt.Errorf("the global registry lists no version %s of %s: %w", req.Version, req.Source, fs.ErrNotExist)
	}

	if adv, blocked := idx.advisories.Blocked(kind, req.Namespace, req.Name, v.Version); blocked {
		return source.Fetched{}, fmt.Errorf("%s %s: %w: %s (%s)", req.Source, v.Version, ErrBlocked, adv.Reason, adv.Decision)
	}

	if req.Commit != "" && req.Commit != v.Commit {
		return source.Fetched{}, fmt.Errorf("%s %s: the global registry lists the commit %s, the lock file %s", req.Source, v.Version, v.Commit, req.Commit)
	}

	fetched, err := f.gitFetch(ctx, source.Request{
		Source: req.Source, Kind: source.KindGit, Repository: v.Repository, Path: v.Path,
		Version: v.Version, Ref: v.Tag, Commit: v.Commit, Digest: v.Digest,
	})
	if err != nil {
		return source.Fetched{}, err
	}

	keys, err := index.ReadKeys(idx.fsys, req.Namespace)
	if err != nil {
		return source.Fetched{}, err
	}

	listing := &source.Listing{Name: entry.Name, Digest: v.Digest, Keys: keys}

	for _, s := range v.Signatures {
		listing.Signatures = append(listing.Signatures, source.ListedSignature{KeyID: s.KeyID, Signature: s.Signature})
	}

	for _, adv := range idx.advisories.For(kind, req.Namespace, req.Name, v.Version) {
		listing.Warnings = append(listing.Warnings, adv.Reason)
	}

	fetched.Origin.Repository = v.Repository
	fetched.Listing = listing

	return fetched, nil
}

// fetchWithoutIndex fetches a version the lock file records as the git
// source it is, when the index could not be read because the registry
// can't be reached (cause); any other cause is returned.
func (f *Fetcher) fetchWithoutIndex(ctx context.Context, req source.Request, cause error) (source.Fetched, error) {
	if !unreachable(ctx, cause) || req.Commit == "" || req.Repository == "" {
		return source.Fetched{}, cause
	}

	return f.gitFetch(ctx, source.Request{
		Source: req.Source, Kind: source.KindGit, Repository: req.Repository, Path: req.Path,
		Version: req.Version, Ref: req.Ref, Commit: req.Commit, Digest: req.Digest,
	})
}

// Tag is a tag of a repository and the commit it points to.
type Tag struct {
	Name   string
	Commit string
}

// Tags lists the tags of a git repository and their commits, from its
// mirror in the cache (or in place, for a repository on the local file
// system).
func (f *Fetcher) Tags(ctx context.Context, repository string) ([]Tag, error) {
	r, err := f.openRepo(ctx, repository)
	if err != nil {
		return nil, err
	}

	return tagCommits(r, "")
}

// Tree returns the files of a git repository at a tag, and the commit of
// the tag.
func (f *Fetcher) Tree(ctx context.Context, repository, tag string) (fs.FS, string, error) {
	fetched, err := f.gitFetch(ctx, source.Request{Kind: source.KindGit, Source: repository, Repository: repository, Path: ".", Ref: tag})
	if err != nil {
		return nil, "", err
	}

	return fetched.FS, fetched.Origin.Commit, nil
}

// WithGlobalRegistry returns a fetcher of the cache, locks and credentials
// of f that reads the global registry at address. A host that serves
// several requests gives each its own: the index one request reads is not
// moved by another, and each is a run of its own, which fetches a mirror
// once.
func (f *Fetcher) WithGlobalRegistry(address string) *Fetcher {
	return &Fetcher{shared: f.shared, global: address, updated: map[string]bool{}}
}
