// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/bacanoo-io/norca/rigger/index"
	"github.com/bacanoo-io/norca/rigger/sign"
	"github.com/bacanoo-io/norca/rigger/source"
)

// What the servers fetch from. A request names addresses, and a server
// reads none of them because it was named: it fetches
//
//   - what the global registry lists at the commit of its last sync, from a
//     repository that is no path on the servers;
//   - a git repository registered as a registry, the versions tagged in
//     the history of the commit of its last sync, under the keys of each
//     registry of that repository;
//   - a tree of a bundle imported into the cluster, for exactly the
//     repository, commit and digest a lock file records.
//
// All need read on the kind of registries, and a private
// repository read on its Variable (rigger_access.go). A directory, an OCI
// registry and any other repository are refused. A stack sent as a package
// is fetched from nothing: every source comes from the files of the
// package, and the servers ask of each what they would ask of it fetched
// (PackageTrust): the keys of the registries of its repository, and the
// listing of the global registry at its last sync. For that they read
// their own registries at the commit of their last sync, which a server
// that did not run the sync fetches (readIndex, mirrorRegistry).

// riggerSources is the fetcher of one request on a server.
type riggerSources struct {
	registries *riggerRegistries
	// fetcher shares the cache of the server and has the index of the
	// global registry of this request.
	fetcher *fetch.Fetcher
	// aclObj is nil when ACLs are off.
	aclObj *acl.ACL

	// repos are the git registries by their repository.
	repos map[string][]*RiggerRegistry
	// global is the global registry with a good sync, nil without one; its
	// index is read when something of it is asked for (readGlobal).
	global *RiggerRegistry
	// globalDir is the index of the global registry at the commit of its
	// last sync; empty when the request has none.
	globalDir string
	// bundled are the modules of the bundles imported into the cluster.
	bundled []riggerBundledModule

	mu sync.Mutex
	// refused is the first refusal, for the code of the answer: the engine
	// passes on only the text of an error of its fetcher.
	refused error
	// indexDir is the index of the global registry at the commit of its
	// last sync as the servers read it for a package (globalListing),
	// whatever the caller may read; empty until read, and while this server
	// does not have it.
	indexDir string
	// copyEngine computes the digests of the copies of the request
	// (registryCopy); nil until the first.
	copyEngine *rigger.Engine
	// copyChecks counts the copies the request checked, at most
	// riggerMaxCopyChecks.
	copyChecks int
	// mirrored are the repositories of git registries whose mirror the
	// request made hold the commit of their last sync (mirrorRegistry).
	mirrored map[string]bool
	// warnings are what the request is told of its sources.
	warnings []string
}

// riggerMaxCopyChecks bounds the sources of git registries without trusted
// keys one request checks by the copy of the servers: a check reads the
// files of a commit and digests them. A source past it is of git.
const riggerMaxCopyChecks = 64

var (
	_ source.Fetcher      = (*riggerSources)(nil)
	_ rigger.PackageTrust = (*riggerSources)(nil)
)

// riggerBundledModule is a module of an imported bundle: what allows it as
// a source, and where it is in the tree.
type riggerBundledModule struct {
	repository, commit, digest, dir string
}

// newRiggerSources returns the sources of a request of the caller's rights.
func (s *Server) newRiggerSources(args structs.RequestWithIdentity) (*riggerSources, error) {
	aclObj, err := s.ResolveACL(args)
	if err != nil {
		return nil, err
	}

	r, err := s.riggerRegistriesOf()
	if err != nil {
		return nil, err
	}

	fetcher, err := s.riggerRequestFetcher()
	if err != nil {
		return nil, err
	}

	src := &riggerSources{registries: r, fetcher: fetcher, aclObj: aclObj, repos: map[string][]*RiggerRegistry{}}

	regs, err := s.riggerRegistryList()
	if err != nil {
		return nil, err
	}

	for _, reg := range regs {
		switch {
		case reg.Spec.Type == riggerRegistryTypeGit:
			src.register(reg)
		case reg.Name == structs.RiggerGlobalRegistry && reg.Status.Commit != "":
			src.global = reg
		}
	}

	return src, nil
}

// register adds a git registry: at the source it has, and at the one of
// its last sync.
func (src *riggerSources) register(reg *RiggerRegistry) {
	for _, address := range []string{reg.Spec.Source, reg.Status.Source} {
		if address == "" {
			continue
		}

		key := fetch.CanonicalRepository(address)
		if !slices.Contains(src.repos[key], reg) {
			src.repos[key] = append(src.repos[key], reg)
		}
	}
}

// only limits a request that names its registry (an install, a detail) to
// that registry.
func (src *riggerSources) only(ctx context.Context, reg *RiggerRegistry) error {
	src.repos = map[string][]*RiggerRegistry{}

	if reg.Spec.Type == riggerRegistryTypeGlobal {
		src.global = reg

		return src.readGlobal(ctx)
	}

	src.register(reg)

	return nil
}

// readGlobal reads the index of the global registry at the commit of its
// last good sync, when it has one. Only what asks for the global registry
// pays for it and needs the rights on it.
func (src *riggerSources) readGlobal(ctx context.Context) error {
	if src.global == nil || src.globalDir != "" {
		return nil
	}

	ctx, err := src.use(ctx, src.global.Status.Source)
	if err != nil {
		return err
	}

	return src.useGlobal(ctx, src.global)
}

// use checks the use of a repository by the caller, and returns the
// context in which it is fetched.
func (src *riggerSources) use(ctx context.Context, repository string) (context.Context, error) {
	out, err := src.registries.srv.useRiggerRepository(ctx, src.aclObj, repository)
	if err != nil {
		return ctx, src.refuse(err)
	}

	return out, nil
}

// useGlobal points the request at the index of the global registry at the
// commit of its last good sync.
func (src *riggerSources) useGlobal(ctx context.Context, reg *RiggerRegistry) error {
	dir, err := src.registries.fetcher.Checkout(ctx, reg.Status.Source, reg.Status.Commit)
	if err != nil {
		return err
	}

	src.fetcher.SetGlobalRegistry(dir)
	src.globalDir = dir

	return nil
}

// refuse records a refusal and returns it.
func (src *riggerSources) refuse(err error) error {
	src.mu.Lock()
	defer src.mu.Unlock()

	if src.refused == nil {
		src.refused = err
	}

	return err
}

// refusal is the first refusal of the request, nil without one.
func (src *riggerSources) refusal() error {
	src.mu.Lock()
	defer src.mu.Unlock()

	return src.refused
}

// mayReadRegistries reports whether the caller may read the kind of
// registries.
func (src *riggerSources) mayReadRegistries() bool {
	return src.aclObj == nil ||
		src.aclObj.AllowObjectOperation(acl.ObjectClusterNamespace, structs.RiggerRegistryKindRef, acl.ObjectCapabilityRead)
}

// authorize checks what every source needs.
func (src *riggerSources) authorize(req source.Request) error {
	if src.mayReadRegistries() {
		return nil
	}

	return src.refuse(structs.NewErrRPCCodedf(http.StatusForbidden,
		"%v: %s needs read on %s", structs.ErrPermissionDenied, req.Source, structs.RiggerRegistryKindRef))
}

// refuseKind refuses a kind of source the servers don't read.
func (src *riggerSources) refuseKind(req source.Request) error {
	return src.refuse(structs.NewErrRPCCodedf(http.StatusBadRequest,
		"%s: the servers fetch only from registered sources, and read no %s:// source: publish it in a git repository and register that as a %s",
		req.Source, req.Kind, structs.RiggerRegistryKindRef))
}

// refuseRepository refuses a repository that is not registered.
func (src *riggerSources) refuseRepository(req source.Request) error {
	return src.refuse(structs.NewErrRPCCodedf(http.StatusBadRequest,
		"%s: the servers fetch only from registered sources, and %s is none: register it (norca object apply of a %s of the type git with that source) and sync it (norca rigger registry sync <name>), or import a bundle of the stack",
		req.Source, req.Repository, structs.RiggerRegistryKindRef))
}

// Versions lists the versions of a source a server may fetch from.
func (src *riggerSources) Versions(ctx context.Context, req source.Request) ([]source.Available, error) {
	switch req.Kind {
	case source.KindGit:
		return src.gitVersions(ctx, req)
	case source.KindGlobal:
		if err := src.authorize(req); err != nil {
			return nil, err
		}

		if err := src.readGlobal(ctx); err != nil {
			return nil, err
		}

		if src.globalDir == "" {
			return nil, src.refuse(errRiggerRegistryNotSynced(structs.RiggerGlobalRegistry))
		}

		return src.fetcher.Versions(ctx, req)
	default:
		return nil, src.refuseKind(req)
	}
}

// Fetch returns a version of a source a server may fetch from.
func (src *riggerSources) Fetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	switch req.Kind {
	case source.KindGit:
		return src.gitFetch(ctx, req)
	case source.KindGlobal:
		return src.globalFetch(ctx, req)
	default:
		return source.Fetched{}, src.refuseKind(req)
	}
}

func (src *riggerSources) gitVersions(ctx context.Context, req source.Request) ([]source.Available, error) {
	if err := src.authorize(req); err != nil {
		return nil, err
	}

	ctx, err := src.use(ctx, req.Repository)
	if err != nil {
		return nil, err
	}

	_, tags, err := src.offered(ctx, req)
	if err != nil {
		return nil, err
	}

	out := make([]source.Available, 0, len(tags))
	for _, tag := range tags {
		out = append(out, source.Available{Version: strings.TrimPrefix(tag.Name, req.TagPrefix), Ref: tag.Name, Commit: tag.Commit})
	}

	return out, nil
}

// gitFetch returns a version of a registered repository as the registry
// had it at its last sync, from the mirror of that sync.
func (src *riggerSources) gitFetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	if err := src.authorize(req); err != nil {
		return source.Fetched{}, err
	}

	ctx, err := src.use(ctx, req.Repository)
	if err != nil {
		return source.Fetched{}, err
	}

	keys := src.trustedKeys(req.Repository)

	// A bundle is a source of its own, for what no sync of a registry
	// offers; it keeps the keys of the registries of its repository.
	if _, ok := src.bundledModule(req); ok && !src.isOffered(ctx, req) {
		if got, ok := src.fromBundle(req); ok {
			got.TrustedKeys = keys

			return got, nil
		}
	}

	repository, tags, err := src.offered(ctx, req)
	if err != nil {
		return source.Fetched{}, err
	}

	name := req.TagPrefix + req.Version
	if req.Ref != "" && req.Ref != name {
		return source.Fetched{}, src.refuse(structs.NewErrRPCCodedf(http.StatusBadRequest,
			"%s: the version %s is tagged %s, not %q", req.Source, req.Version, name, req.Ref))
	}

	i := slices.IndexFunc(tags, func(tag fetch.Tag) bool { return tag.Name == name })
	if i < 0 {
		return source.Fetched{}, fmt.Errorf("%s has no tag %s at the last sync of its registry (norca rigger registry sync fetches newer ones): %w",
			req.Repository, name, fs.ErrNotExist)
	}

	commit := tags[i].Commit
	if req.Commit != "" && req.Commit != commit {
		return source.Fetched{}, fmt.Errorf("%s %s: %w (%s, now %s)", req.Repository, name, fetch.ErrTagMoved, req.Commit, commit)
	}

	dir, err := src.registries.fetcher.Checkout(ctx, repository, commit)
	if err != nil {
		return source.Fetched{}, err
	}

	return source.Fetched{
		FS: fetch.TreeFS(dir), Dir: path.Clean(req.Path), TrustedKeys: keys,
		Origin: source.Origin{Source: req.Source, Version: req.Version, Ref: name, Commit: commit},
	}, nil
}

// isOffered reports whether a synced registry offers the locked version of
// a request at its commit.
func (src *riggerSources) isOffered(ctx context.Context, req source.Request) bool {
	if src.syncedAt(req.Repository) == nil {
		return false
	}

	_, tags, err := src.offered(ctx, req)

	return err == nil && slices.Contains(tags, fetch.Tag{Name: req.TagPrefix + req.Version, Commit: req.Commit})
}

// syncedAt returns the registries with a good sync of the repository.
func (src *riggerSources) syncedAt(repository string) []*RiggerRegistry {
	key := fetch.CanonicalRepository(repository)

	var out []*RiggerRegistry

	for _, reg := range src.repos[key] {
		if reg.Status.Commit != "" && fetch.CanonicalRepository(reg.Status.Source) == key {
			out = append(out, reg)
		}
	}

	return out
}

// offered returns the tags of a request that each synced registry of its
// repository has at the commit of its sync, and the address to read them
// by.
func (src *riggerSources) offered(ctx context.Context, req source.Request) (string, []fetch.Tag, error) {
	regs := src.repos[fetch.CanonicalRepository(req.Repository)]
	if len(regs) == 0 {
		return "", nil, src.refuseRepository(req)
	}

	synced := src.syncedAt(req.Repository)
	if len(synced) == 0 {
		return "", nil, src.refuse(errRiggerRegistryNotSynced(regs[0].Name))
	}

	var out []fetch.Tag

	for i, reg := range synced {
		tags, err := src.registries.fetcher.TagsAt(ctx, reg.Status.Source, reg.Status.Commit, req.TagPrefix)
		if err != nil {
			return "", nil, fmt.Errorf("the registry %q: %w", reg.Name, err)
		}

		if i == 0 {
			out = tags

			continue
		}

		out = slices.DeleteFunc(out, func(tag fetch.Tag) bool { return !slices.Contains(tags, tag) })
	}

	return synced[0].Status.Source, out, nil
}

// trustedKeys are the rules of every registry of a repository: one that
// asks for a signature can't be gone around by a second one that does not.
func (src *riggerSources) trustedKeys(repository string) [][]string {
	var out [][]string

	for _, reg := range src.repos[fetch.CanonicalRepository(repository)] {
		if len(reg.Spec.TrustedKeys) > 0 {
			out = append(out, reg.Spec.TrustedKeys)
		}
	}

	return out
}

// globalFetch returns a version the global registry lists at its last
// sync. The repository is the one the entry lists, never the one a lock
// file says, and no path on the servers.
func (src *riggerSources) globalFetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	if err := src.authorize(req); err != nil {
		return source.Fetched{}, err
	}

	if err := src.readGlobal(ctx); err != nil {
		return source.Fetched{}, err
	}

	listed, err := src.listed(req)
	if err != nil {
		// Only what the index does not list: a listed version that is
		// blocked stays blocked, bundle or not.
		return src.unlistedFetch(ctx, req, err)
	}

	if ctx, err = src.use(ctx, listed.Repository); err != nil {
		return source.Fetched{}, err
	}

	if fetch.LocalRepository(listed.Repository) {
		return source.Fetched{}, src.refuse(structs.NewErrRPCCodedf(http.StatusBadRequest,
			"%s %s: the repository %q of the entry of the global registry is a path on the servers", req.Source, req.Version, listed.Repository))
	}

	// The fetcher reads the repository from the entry. With that of the
	// lock it would fall back to the git source without the listing when
	// the index can't be read: no signature, no digest, no advisory.
	req.Repository = ""

	return src.fetcher.Fetch(ctx, req)
}

// unlistedFetch returns what a bundle has of a version the index does not
// list, else the error that says so.
func (src *riggerSources) unlistedFetch(ctx context.Context, req source.Request, notListed error) (source.Fetched, error) {
	if _, ok := src.bundledModule(req); !ok {
		return source.Fetched{}, notListed
	}

	if _, err := src.use(ctx, req.Repository); err != nil {
		return source.Fetched{}, err
	}

	got, ok := src.fromBundle(req)
	if !ok {
		return source.Fetched{}, notListed
	}

	got.Origin.Repository = req.Repository
	got.TrustedKeys = src.trustedKeys(req.Repository)

	return got, nil
}

// listed returns what the index of the request lists of a version.
func (src *riggerSources) listed(req source.Request) (*index.Version, error) {
	if src.globalDir == "" {
		return nil, src.notSyncedGlobal(req)
	}

	kind := index.KindModule
	if req.Stack {
		kind = index.KindStack
	}

	entry, err := index.ReadEntry(os.DirFS(src.globalDir), kind, req.Namespace, req.Name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", unlistedEntry(kind, req), err)
	}

	v := entry.Version(req.Version)
	if v == nil {
		return nil, fmt.Errorf("%s: %w", unlistedVersion(req), fs.ErrNotExist)
	}

	return v, nil
}

// unlistedEntry says that the index of the global registry has no entry of
// the module or stack of req.
func unlistedEntry(kind index.Kind, req source.Request) string {
	return fmt.Sprintf("the global registry at its last sync lists no %s %s", kind, req.Source)
}

// unlistedVersion says that the index of the global registry lists no
// version of req.
func unlistedVersion(req source.Request) string {
	return fmt.Sprintf("the global registry at its last sync lists no version %s of %s", req.Version, req.Source)
}

// notSyncedGlobal is the error of a global registry without a sync; a
// refusal unless a bundle has what the request locks.
func (src *riggerSources) notSyncedGlobal(req source.Request) error {
	err := errRiggerRegistryNotSynced(structs.RiggerGlobalRegistry)
	if _, ok := src.bundledModule(req); ok {
		return err
	}

	return src.refuse(err)
}

// bundledModule finds the module of an imported bundle that a request
// locks: the same repository, commit and digest.
func (src *riggerSources) bundledModule(req source.Request) (riggerBundledModule, bool) {
	if req.Commit == "" || req.Digest == "" || req.Repository == "" {
		return riggerBundledModule{}, false
	}

	want := fetch.CanonicalRepository(req.Repository)

	i := slices.IndexFunc(src.bundled, func(m riggerBundledModule) bool {
		return m.commit == req.Commit && m.digest == req.Digest && m.repository == want
	})
	if i < 0 {
		return riggerBundledModule{}, false
	}

	return src.bundled[i], true
}

// fromBundle returns what a request locks from the tree of a bundle. The
// engine checks the digest.
func (src *riggerSources) fromBundle(req source.Request) (source.Fetched, bool) {
	mod, ok := src.bundledModule(req)
	if !ok {
		return source.Fetched{}, false
	}

	return source.Fetched{
		FS: os.DirFS(src.registries.fetcher.BundleDir(mod.repository, mod.commit, mod.dir, mod.digest)), Dir: path.Clean(mod.dir),
		Origin: source.Origin{Source: req.Source, Version: req.Version, Ref: req.Ref, Commit: req.Commit},
	}, true
}

// PackageTrust is what the servers ask of a source of a package, which they
// did not fetch, as they ask it of one they fetch: a module or stack of a
// git repository is signed by a key of each registry of the repository that
// has trusted keys; a version the global registry lists at its last sync
// has the digest it lists and a signature of a key of its namespace, and
// one it blocks is refused; while this server has no index of the global
// registry, every source of it is. Any other source has no rules of the
// servers.
// A source is of a registry (rigger.SourceTrust.Registry) when the servers
// vouch for its content: of the global registry, which lists it; of a
// repository registered as a registry with trusted keys, which sign it; of
// one without, when the copy of the servers has it (gitPackageTrust). A
// registry block of a stack may name any repository.
func (src *riggerSources) PackageTrust(ctx context.Context, req source.Request) (rigger.SourceTrust, error) {
	switch req.Kind {
	case source.KindGit:
		return src.gitPackageTrust(ctx, req)
	case source.KindGlobal:
		listing, err := src.packageListing(ctx, req)

		return rigger.SourceTrust{Listing: listing, Registry: true}, err
	default:
		return rigger.SourceTrust{}, nil
	}
}

// gitPackageTrust is what the servers ask of a source of a package of a git
// repository. One of a registered repository without trusted keys is of a
// registry only by the copy of the servers (registryCopy): the files of the
// commit the tag of the version names, as their mirror of the repository
// has them, which the files of the package must match. They fetch only the
// commit of the last sync of the registry (mirrorRegistry): a version they
// don't have at it leaves the source of git.
func (src *riggerSources) gitPackageTrust(ctx context.Context, req source.Request) (rigger.SourceTrust, error) {
	t := rigger.SourceTrust{TrustedKeys: src.trustedKeys(req.Repository)}

	switch {
	case len(src.repos[fetch.CanonicalRepository(req.Repository)]) == 0:
		return t, nil
	case len(t.TrustedKeys) > 0:
		t.Registry = true

		return t, nil
	}

	c, err := src.registryCopy(ctx, req)
	if err != nil || c == nil {
		return t, err
	}

	t.Registry, t.Copy = true, c

	return t, nil
}

// fetchIndex fetches the index of the global registry at the commit of its
// last good sync, with the credentials of the registry. A failure is a
// refusal of 503: the index may be there at the next try.
func (src *riggerSources) fetchIndex(ctx context.Context, repository, commit string) (string, error) {
	ctx, err := src.registries.srv.useRiggerRepository(ctx, nil, repository)
	if err != nil {
		return "", err
	}

	dir, err := src.registries.fetcher.Checkout(ctx, repository, commit)
	if err != nil {
		return "", structs.NewErrRPCCodedf(http.StatusServiceUnavailable,
			"the index of the global registry at its last sync is not on this server, and fetching it failed: %v", err)
	}

	return dir, nil
}

// registryCopy is the copy the servers have of a source of a git registry
// at the commit the lock file records, nil when they have none to check it
// by. The commit is the version only when the tag of the version names it
// now, as a fetch of the version by its name takes it (and refuses another
// commit): the mirror has every ref of the repository, and keeps objects
// whose refs are gone, so a commit of it is not a version. A tag that is
// not there, or names another commit, leaves the source of git, as the
// servers fetch nothing for it but the commit of the last sync of the
// registry, when their mirror lacks it (mirrorRegistry). So does a commit
// that the commit of that sync does not reach (synced): every server has
// the same copy, whatever its mirror fetched since. The copy is the files of the whole commit,
// as a fetch extracts it, read of the objects of git as the module or stack
// is loaded: its directory and any other it reads (a local child module of
// ../lib). A copy that does not load as the module or stack has no digest:
// no files match it.
func (src *riggerSources) registryCopy(ctx context.Context, req source.Request) (*rigger.SourceCopy, error) {
	if req.Commit == "" || req.Version == "" {
		return nil, nil
	}

	if !src.takeCopyCheck() {
		return nil, nil
	}

	if src.copyEngine == nil {
		eng, err := src.registries.srv.riggerFetchEngine(src.registries.fetcher)
		if err != nil {
			return nil, err
		}

		src.copyEngine = eng
	}

	c := &rigger.SourceCopy{Commit: req.Commit}
	read := func(files fs.FS) error {
		digest, err := src.copyEngine.SourcedDigest(ctx, files, rigger.SourcedModule{Path: req.Path, Stack: req.Stack})
		if err == nil {
			c.Digest = digest
		}

		return nil
	}

	tag := req.TagPrefix + req.Version

	ok, err := src.registries.fetcher.TaggedFiles(ctx, req.Repository, tag, req.Commit, read)
	if err != nil {
		return nil, err
	}

	if !ok && src.mirrorRegistry(ctx, req.Repository) {
		if ok, err = src.registries.fetcher.TaggedFiles(ctx, req.Repository, tag, req.Commit, read); err != nil {
			return nil, err
		}
	}

	if !ok {
		return nil, nil
	}

	// What the mirror holds past the last good sync (a version tagged
	// since, which a fetch of this server took) is no version of the copy:
	// another server, which has only the sync, would not take it.
	if synced, err := src.synced(ctx, req.Repository, req.Commit); err != nil || !synced {
		return nil, err
	}

	return c, nil
}

// synced reports whether commit is the commit of the last good sync of a
// git registry of repository, which the servers recorded, or one before
// it. The mirror of this server holds that commit after mirrorRegistry.
func (src *riggerSources) synced(ctx context.Context, repository, commit string) (bool, error) {
	key := fetch.CanonicalRepository(repository)

	for _, reg := range src.repos[key] {
		if reg.Status.Commit == "" || fetch.CanonicalRepository(reg.Status.Source) != key {
			continue
		}

		in, err := src.registries.fetcher.Reaches(ctx, repository, reg.Status.Commit, commit)
		if err == nil && !in && src.mirrorRegistry(ctx, repository) {
			in, err = src.registries.fetcher.Reaches(ctx, repository, reg.Status.Commit, commit)
		}

		if err != nil || in {
			return in, err
		}
	}

	return false, nil
}

// mirrorRegistry makes the mirror of this server hold the commit of the
// last good sync of the git registry of repository, which the servers
// recorded, once per repository in a request: a server that did not run
// the sync (a leader elected after it) fetches it, as the sync did, with
// the credentials of the registry. It reports whether the mirror may have
// changed, so that the copy is looked for again. A failure leaves the
// source of git, and the request is told.
func (src *riggerSources) mirrorRegistry(ctx context.Context, repository string) bool {
	key := fetch.CanonicalRepository(repository)

	src.mu.Lock()
	tried := src.mirrored[key]
	if src.mirrored == nil {
		src.mirrored = map[string]bool{}
	}
	src.mirrored[key] = true
	src.mu.Unlock()

	if tried {
		return false
	}

	i := slices.IndexFunc(src.repos[key], func(reg *RiggerRegistry) bool {
		return reg.Status.Commit != "" && fetch.CanonicalRepository(reg.Status.Source) == key
	})
	if i < 0 {
		return false
	}

	ctx, err := src.registries.srv.useRiggerRepository(ctx, nil, repository)
	if err == nil {
		err = src.registries.fetcher.Mirror(ctx, repository, src.repos[key][i].Status.Commit)
	}

	if err != nil {
		src.mu.Lock()
		src.warnings = append(src.warnings, fmt.Sprintf(
			"the copy of the registry %s at its last sync could not be fetched, so its sources are of the kind git: %v",
			src.repos[key][i].Name, err))
		src.mu.Unlock()

		return false
	}

	return true
}

// takeCopyCheck counts a check of a copy; false past riggerMaxCopyChecks,
// which the request is told of once.
func (src *riggerSources) takeCopyCheck() bool {
	src.mu.Lock()
	defer src.mu.Unlock()

	if src.copyChecks == riggerMaxCopyChecks {
		src.copyChecks++
		src.warnings = append(src.warnings, fmt.Sprintf(
			"the servers check at most %d sources of git registries without trusted keys by their copy in one request: the others are of the kind git",
			riggerMaxCopyChecks))
	}

	if src.copyChecks > riggerMaxCopyChecks {
		return false
	}

	src.copyChecks++

	return true
}

// sourceWarnings are what the request is told of its sources.
func (src *riggerSources) sourceWarnings() []string {
	src.mu.Lock()
	defer src.mu.Unlock()

	return slices.Clone(src.warnings)
}

// packageListing is the listing of the global registry for a source of a
// package (globalListing). The servers read the index whatever the caller
// may read, and only a caller with read on the kind of registries learns
// what it says: another one learns neither the advisories of the version
// nor why its listing refuses it, only that it is refused. The listing the
// engine gets for it has no advisories, and its digest and its name are
// those the caller sent, or the source is refused here.
//
// A source of a package is locked: its digest (req.Digest) is the one of its
// files, or the lock file refuses it. What the engine checks of a listing
// that tells what it lists (its name, its digest, the keys of its
// namespace) is checked here for such a caller; a signature of a key of the
// namespace the engine checks with an error that names only the source and
// version.
func (src *riggerSources) packageListing(ctx context.Context, req source.Request) (*source.Listing, error) {
	listing, refusal, err := src.globalListing(ctx, req)

	if src.mayReadRegistries() {
		if refusal != nil {
			return nil, src.refuse(refusal)
		}

		return listing, err
	}

	refused := err != nil || refusal != nil
	if listing != nil && !refused {
		refused = listing.Name != req.Name || listing.Digest != req.Digest || checkListingKeys(listing) != nil
	}

	if refused {
		return nil, src.refuse(structs.NewErrRPCCodedf(http.StatusBadRequest,
			"%s %s: the global registry refuses the version; why needs read on %s",
			req.Source, req.Version, structs.RiggerRegistryKindRef))
	}

	if listing != nil {
		listing.Warnings = nil
	}

	return listing, nil
}

// checkListingKeys checks that the keys of the namespace a listing has
// parse, as the engine parses them.
func checkListingKeys(l *source.Listing) error {
	for _, text := range l.Keys {
		if _, err := sign.ParsePublicKey(text); err != nil {
			return err
		}
	}

	return nil
}

// globalListing is what the global registry lists of the version of req at
// its last sync. The servers read the index to check a package whatever the
// caller may read: the listing only refuses more. refusal is the refusal of
// a version the index does not list, as a fetch by its name refuses it, of
// one it blocks, with the reason of the index, and of any version while
// this server does not have the index: what it can't check, it does not
// take.
func (src *riggerSources) globalListing(ctx context.Context, req source.Request) (listing *source.Listing, refusal, err error) {
	dir, err := src.readIndex(ctx)
	if err != nil {
		return nil, nil, err
	}

	if dir == "" {
		return nil, errRiggerIndexNotSynced, nil
	}

	idx := os.DirFS(dir)

	kind := index.KindModule
	if req.Stack {
		kind = index.KindStack
	}

	entry, err := index.ReadEntry(idx, kind, req.Namespace, req.Name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "%s", unlistedEntry(kind, req)), nil
	}

	if err != nil {
		return nil, nil, err
	}

	v := entry.Version(req.Version)
	if v == nil {
		return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "%s", unlistedVersion(req)), nil
	}

	advisories, err := index.ReadAdvisories(idx)
	if err != nil {
		return nil, nil, err
	}

	if adv, ok := advisories.Blocked(kind, req.Namespace, req.Name, v.Version); ok {
		return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "%s %s: %v: %s (%s)",
			req.Source, v.Version, fetch.ErrBlocked, adv.Reason, adv.Decision), nil
	}

	keys, err := index.ReadKeys(idx, req.Namespace)
	if err != nil {
		return nil, nil, err
	}

	listing = &source.Listing{Name: entry.Name, Digest: v.Digest, Keys: keys}

	for _, s := range v.Signatures {
		listing.Signatures = append(listing.Signatures, source.ListedSignature{KeyID: s.KeyID, Signature: s.Signature})
	}

	for _, adv := range advisories.For(kind, req.Namespace, req.Name, v.Version) {
		listing.Warnings = append(listing.Warnings, adv.Reason)
	}

	return listing, nil, nil
}

// errRiggerIndexNotSynced refuses a source of the global registry in a
// package while the global registry has no good sync: a version it blocks
// would pass unchecked. Only a sync ends it.
var errRiggerIndexNotSynced = structs.NewErrRPCCodedf(http.StatusServiceUnavailable,
	"the global registry has no good sync yet; run norca rigger registry sync global")

// readIndex returns the index of the global registry at the commit of its
// last good sync, empty without one: the tree in the cache of this server,
// extracted from the mirror a sync fetched, or else fetched now. A server
// that did not run the sync (a leader elected after it) fetches that
// commit, which the servers recorded, as it fetches the index for a
// published stack (readGlobal): the servers' own registry, at a commit
// they pinned, whatever the caller may read. A package makes the servers
// fetch nothing else.
func (src *riggerSources) readIndex(ctx context.Context) (string, error) {
	src.mu.Lock()
	dir := src.indexDir
	src.mu.Unlock()

	if dir != "" || src.global == nil {
		return dir, nil
	}

	if src.globalDir != "" {
		return src.globalDir, nil
	}

	reg := src.global.Status

	dir, ok, err := src.registries.fetcher.CachedCheckout(ctx, reg.Source, reg.Commit)
	if err != nil {
		return "", err
	}

	if !ok {
		if dir, err = src.fetchIndex(ctx, reg.Source, reg.Commit); err != nil {
			return "", err
		}
	}

	src.mu.Lock()
	src.indexDir = dir
	src.mu.Unlock()

	return dir, nil
}
