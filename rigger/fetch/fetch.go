// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package fetch is the fetcher of Rigger (source.Fetcher): git repositories
// through go-git (no git program), OCI registries, directories, the global
// registry, and the built-in modules. What it fetches is kept in a cache directory, a version
// of a repository by its commit (design 12.6).
package fetch

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	git "github.com/go-git/go-git/v5"

	"github.com/bacanoo-io/norca/rigger/builtin"
	"github.com/bacanoo-io/norca/rigger/internal/targz"
	"github.com/bacanoo-io/norca/rigger/oci"
	"github.com/bacanoo-io/norca/rigger/source"
	"github.com/bacanoo-io/norca/rigger/version"
)

// Fetcher fetches modules into a cache directory.
type Fetcher struct {
	*shared

	// global is the address of the global registry; index is its files,
	// read once per run. indexMu guards the two and is never held over the
	// network; indexLoad lets one caller at a time read the index, and the
	// others wait for it no longer than their contexts.
	global    string
	indexMu   sync.Mutex
	index     *globalIndex
	indexLoad keyedLock

	// A run is the life of a fetcher; of a host that serves requests, a
	// request (WithGlobalRegistry).
	mu       sync.Mutex      // guards updated, verified and away, never held over the network
	updated  map[string]bool // mirrors fetched in this run
	verified map[string]bool // trees of the cache checked or extracted in this run
	// away are the mirrors whose repositories could not be reached in this
	// run, and the error of the dial (fetchMirror).
	away map[string]error
}

// shared is what the fetchers of one cache share (WithGlobalRegistry).
type shared struct {
	cache string
	oci   *oci.Client

	// repos serializes the fetches of one mirror, by its directory.
	repos keyedLock

	// credentials returns the credentials of a git repository; nil reads
	// every repository anonymously (SetCredentials).
	credentials CredentialsFunc

	// limits bound what is extracted of one commit (SetLimits).
	limits Limits

	// windowsNames is set where the names of files are those of Windows
	// (holdable).
	windowsNames bool
}

var _ source.Fetcher = (*Fetcher)(nil)

// New returns a fetcher with its cache in dir.
func New(dir string) *Fetcher {
	installKeepOrigin()

	return &Fetcher{
		shared:  &shared{cache: dir, oci: oci.NewClient(), limits: DefaultLimits(), windowsNames: runtime.GOOS == "windows"},
		global:  DefaultGlobalRegistry,
		updated: map[string]bool{},
	}
}

// SetOCICredentials sets where the credentials of an OCI registry come
// from, by its host (oci.Client.SetCredentials); without it every registry
// is read anonymously. It is set before the fetcher is used.
func (f *Fetcher) SetOCICredentials(fn oci.CredentialsFunc) {
	f.oci.SetCredentials(fn)
}

// CacheDir is the cache of the rigger program: RIGGER_CACHE_DIR, else rigger in the
// cache directory of the user.
func CacheDir() (string, error) {
	if dir := os.Getenv("RIGGER_CACHE_DIR"); dir != "" {
		return dir, nil
	}

	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "rigger"), nil
}

// Versions returns the versions of the module of req.
func (f *Fetcher) Versions(ctx context.Context, req source.Request) ([]source.Available, error) {
	switch req.Kind {
	case source.KindGit:
		return f.gitVersions(ctx, req)
	case source.KindDirectory, source.KindBuiltin:
		return []source.Available{{}}, nil
	case source.KindOCI:
		return f.ociVersions(ctx, req)
	case source.KindGlobal:
		return f.globalVersions(ctx, req)
	default:
		return nil, fmt.Errorf("%w: kind %q", source.ErrAddress, req.Kind)
	}
}

// Fetch returns the files of the version of req.
func (f *Fetcher) Fetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	origin := source.Origin{Source: req.Source, Version: req.Version, Ref: req.Ref}

	switch req.Kind {
	case source.KindGit:
		return f.gitFetch(ctx, req)
	case source.KindOCI:
		return f.ociFetch(ctx, req)
	case source.KindGlobal:
		return f.globalFetch(ctx, req)
	case source.KindDirectory:
		info, err := os.Stat(req.Repository)
		if err != nil {
			return source.Fetched{}, err
		}

		if !info.IsDir() {
			return source.Fetched{}, fmt.Errorf("%s is not a directory", req.Repository)
		}

		return source.Fetched{FS: os.DirFS(req.Repository), Dir: ".", Origin: origin}, nil
	case source.KindBuiltin:
		dir := path.Clean(req.Path)
		if _, err := fs.Stat(builtin.FS(), dir+"/metadata.hcl"); err != nil {
			return source.Fetched{}, fmt.Errorf("rigger has no built-in module %s: %w", path.Base(dir), fs.ErrNotExist)
		}

		return source.Fetched{FS: builtin.FS(), Dir: dir, Origin: origin}, nil
	default:
		return source.Fetched{}, fmt.Errorf("%w: kind %q", source.ErrAddress, req.Kind)
	}
}

// SSHRepository reports whether a repository is read over ssh: an ssh URL
// or an scp-like address.
func SSHRepository(repo string) bool {
	return strings.HasPrefix(repo, "ssh://") || source.IsSCPAddress(repo)
}

// RepositoryURL is the URL a repository is read by: an scp-like address
// as it is, a host and a path https.
func RepositoryURL(repo string) string { return repositoryURL(repo) }

// repositoryURL is the URL a repository is read by: an scp-like address is
// one for git, another host and path is https.
func repositoryURL(repo string) string {
	if source.IsSCPAddress(repo) {
		return repo
	}

	for _, s := range []string{"https://", "http://", "ssh://", "file://", "/"} {
		if strings.HasPrefix(repo, s) {
			return repo
		}
	}

	return "https://" + repo
}

// CanonicalRepository is a repository in the one spelling a host compares
// it by: a host and a path is https, a path is file://, no slash at the end.
func CanonicalRepository(repo string) string {
	if dir, ok := localPath(repo); ok {
		return "file://" + path.Clean(filepath.ToSlash(dir))
	}

	return strings.TrimRight(repositoryURL(repo), "/")
}

// LocalRepository reports whether a repository is a path on the machine
// that fetches it.
func LocalRepository(repo string) bool {
	_, ok := localPath(repo)

	return ok
}

// mirrorDir is the directory of the bare mirror of a repository in the
// cache.
func (f *Fetcher) mirrorDir(repo string) string {
	sum := sha256.Sum256([]byte(repositoryURL(repo)))

	return filepath.Join(f.cache, "git", hex.EncodeToString(sum[:12])+".git")
}

// gitVersions lists the tags of the module: <prefix><version>.
func (f *Fetcher) gitVersions(ctx context.Context, req source.Request) ([]source.Available, error) {
	r, err := f.openRepo(ctx, req.Repository)
	if err != nil {
		return nil, err
	}

	tags, err := tagCommits(r, req.TagPrefix)
	if err != nil {
		return nil, err
	}

	versions := make([]source.Available, 0, len(tags))

	for _, tag := range tags {
		versions = append(versions, source.Available{
			Version: strings.TrimPrefix(tag.Name, req.TagPrefix), Ref: tag.Name, Commit: tag.Commit,
		})
	}

	return versions, nil
}

// ErrTagMoved is the error of a tag that points to another commit than the
// lock file recorded (design 7.2: a tag is never moved).
var ErrTagMoved = errors.New("the tag points to another commit than the lock file records")

// commitPattern is the full hash of a commit as a lock file or a bundle
// names one: SHA-1, or SHA-256 (which the cache may hold of a bundle; the
// fetcher itself reads SHA-1, commitHash).
var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// repositoryKey names a repository in the cache. What is kept is its
// repository's: a commit or a digest is no secret, and one that served
// every repository would give the content of a private one to who names it.
func repositoryKey(repository string) string {
	sum := sha256.Sum256([]byte(CanonicalRepository(repository)))

	return hex.EncodeToString(sum[:12])
}

// TreeDir is the directory of the full tree of a commit of a repository in
// the cache.
func (f *Fetcher) TreeDir(repository, commit string) string {
	return filepath.Join(f.cache, "trees", repositoryKey(repository), commit)
}

// BundleDir is the directory of a module imported from a bundle: the tree
// of its directories at a commit of a repository, by the directory and the
// digest of the module. A commit may have many modules, and their bundles
// don't have each other's; the full trees are apart.
func (f *Fetcher) BundleDir(repository, commit, dir, digest string) string {
	sum := sha256.Sum256([]byte(path.Clean(dir) + "\x00" + digest))

	return filepath.Join(f.cache, "bundles", repositoryKey(repository), commit, hex.EncodeToString(sum[:12]))
}

// cachedTree returns a tree of the commit the request locks, for when the
// repository can't be reached: the full tree, else the files of a bundle.
func (f *Fetcher) cachedTree(req source.Request) (source.Fetched, bool) {
	if !commitPattern.MatchString(req.Commit) {
		return source.Fetched{}, false
	}

	for i, dir := range []string{f.TreeDir(req.Repository, req.Commit), f.BundleDir(req.Repository, req.Commit, req.Path, req.Digest)} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(req.Path), "metadata.hcl")); err != nil {
			continue
		}

		// A full tree is checked; the files of a bundle were checked
		// against the digest of the module when it was imported.
		fsys, ok := TreeFS(dir), true
		if i == 0 {
			fsys, ok = f.offlineFS(dir)
		}

		if ok {
			return source.Fetched{
				FS: fsys, Dir: req.Path,
				Origin: source.Origin{Source: req.Source, Version: req.Version, Ref: req.Ref, Commit: req.Commit},
			}, true
		}
	}

	return source.Fetched{}, false
}

// treeWithoutNetwork returns the cached tree of the commit the request
// locks when the repository could not be opened because it can't be
// reached, or because it is a directory this machine does not have (cause);
// any other cause is returned.
func (f *Fetcher) treeWithoutNetwork(ctx context.Context, req source.Request, cause error) (source.Fetched, error) {
	if unreachable(ctx, cause) || ctx.Err() == nil && errors.Is(cause, errNoDirectory) {
		if cached, ok := f.cachedTree(req); ok {
			return cached, nil
		}
	}

	return source.Fetched{}, cause
}

// gitFetch extracts the tree of the commit of the tag into the cache. When
// the repository can't be reached (treeWithoutNetwork), a cached tree of the
// commit the lock file records serves (an install without a network, from
// a bundle). A repository that answers and refuses the caller does not make
// the cache serve: the tree may be there because another caller, with
// credentials, fetched it.
func (f *Fetcher) gitFetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	dir, err := treePath(req.Path)
	if err != nil {
		return source.Fetched{}, err
	}

	req.Path = dir

	r, err := f.openRepo(ctx, req.Repository)
	if err != nil {
		return f.treeWithoutNetwork(ctx, req, err)
	}

	ref := req.Ref
	if ref == "" {
		ref = req.TagPrefix + req.Version
	}

	r, commit, err := f.tagOf(ctx, r, req.Repository, ref)
	if err != nil {
		return source.Fetched{}, err
	}

	if req.Commit != "" && req.Commit != commit {
		return source.Fetched{}, fmt.Errorf("%s %s: %w (%s, now %s)", req.Repository, ref, ErrTagMoved, req.Commit, commit)
	}

	tree := f.TreeDir(req.Repository, commit)

	fsys, ok := f.cachedFS(tree)
	if !ok {
		if err := f.extract(r, commit, tree); err != nil {
			return source.Fetched{}, fmt.Errorf("%s %s: %w", source.Redact(req.Repository), ref, err)
		}

		fsys = TreeFS(tree)
	}

	return source.Fetched{
		FS: fsys, Dir: req.Path,
		Origin: source.Origin{Source: req.Source, Version: req.Version, Ref: ref, Commit: commit},
	}, nil
}

// tagOf returns the commit of a tag of a repository, and the repository it
// was found in: r, else its mirror fetched once more (a host that runs long,
// a server, fetched the mirror earlier, and a version may be tagged since).
// The error matches fs.ErrNotExist only when the repository has no such
// tag (errNoTag): a tag that can't be read and a fetch that failed are
// their own errors.
func (f *Fetcher) tagOf(ctx context.Context, r *git.Repository, repository, tag string) (*git.Repository, string, error) {
	commit, err := tagCommit(r, tag)

	if _, local := localPath(repository); !local && errors.Is(err, errNoTag) {
		fresh, ferr := f.refresh(ctx, repository)
		if ferr != nil {
			return nil, "", fmt.Errorf("%s: the tag %s is not in the mirror, and fetching it once more failed: %w", source.Redact(repository), tag, ferr)
		}

		r = fresh
		commit, err = tagCommit(r, tag)
	}

	switch {
	case errors.Is(err, errNoTag):
		return nil, "", fmt.Errorf("%s has no tag %s: %w", source.Redact(repository), tag, fs.ErrNotExist)
	case err != nil:
		return nil, "", fmt.Errorf("%s: the tag %s: %w", source.Redact(repository), tag, err)
	default:
		return r, commit, nil
	}
}

// ociVersions lists the tags of a repository that are versions.
func (f *Fetcher) ociVersions(ctx context.Context, req source.Request) ([]source.Available, error) {
	tags, err := f.oci.Tags(ctx, req.Repository)
	if err != nil {
		return nil, err
	}

	var out []source.Available

	for _, tag := range tags {
		if _, err := version.Parse(tag); err == nil {
			out = append(out, source.Available{Version: tag, Ref: tag})
		}
	}

	return out, nil
}

// OCIDir is the directory of the layer of a manifest of a repository in
// the cache.
func (f *Fetcher) OCIDir(repository, manifest string) string {
	return filepath.Join(f.cache, "oci", repositoryKey(repository), strings.TrimPrefix(manifest, "sha256:"))
}

// ociFetch resolves the tag of a version to its manifest, refuses a
// manifest other than the one the lock file records, and extracts its
// layer into the cache. When the registry can't be reached (unreachable),
// the cached layer of the locked manifest serves; not when it answers and
// refuses, as for a git repository.
func (f *Fetcher) ociFetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	tag := req.Ref
	if tag == "" {
		tag = req.Version
	}

	origin := source.Origin{Source: req.Source, Version: req.Version, Ref: tag}

	if req.Commit != "" && !oci.ValidDigest(req.Commit) {
		return source.Fetched{}, fmt.Errorf("%s:%s: the lock file records %q: %w", req.Repository, tag, req.Commit, oci.ErrDigest)
	}

	lockedDir, err := treePath(req.Path)
	if err != nil {
		return source.Fetched{}, err
	}

	m, digest, err := f.oci.Resolve(ctx, req.Repository, tag)
	if err != nil {
		if !unreachable(ctx, err) {
			return source.Fetched{}, err
		}

		if cached, ok := f.cachedLayer(req, lockedDir, origin); ok {
			return cached, nil
		}

		return source.Fetched{}, err
	}

	if req.Commit != "" && req.Commit != digest {
		return source.Fetched{}, fmt.Errorf("%s:%s: %w (%s, now %s)", req.Repository, tag, ErrTagMoved, req.Commit, digest)
	}

	dir := f.OCIDir(req.Repository, digest)

	fsys, ok := f.cachedFS(dir)
	if !ok {
		if err := f.extractLayer(ctx, req.Repository, m.Layers[0].Digest, dir); err != nil {
			return source.Fetched{}, err
		}

		fsys = TreeFS(dir)
	}

	mod := oci.ModuleOf(m)

	modDir, err := treePath(mod.Path)
	if err != nil {
		return source.Fetched{}, fmt.Errorf("%s:%s: the module path %w", req.Repository, tag, err)
	}

	origin.Commit = digest

	return source.Fetched{FS: fsys, Dir: modDir, Origin: origin}, nil
}

// cachedLayer returns the layer of the manifest the request locks when
// the registry can't be reached; dir is the checked path of the module in
// it.
func (f *Fetcher) cachedLayer(req source.Request, dir string, origin source.Origin) (source.Fetched, bool) {
	if req.Commit == "" || req.Path == "" {
		return source.Fetched{}, false
	}

	layer := f.OCIDir(req.Repository, req.Commit)
	if _, err := os.Stat(filepath.Join(layer, filepath.FromSlash(dir), "metadata.hcl")); err != nil {
		return source.Fetched{}, false
	}

	fsys, ok := f.offlineFS(layer)
	if !ok {
		return source.Fetched{}, false
	}

	origin.Commit = req.Commit

	return source.Fetched{FS: fsys, Dir: dir, Origin: origin}, true
}

// extractLayer writes the files of a layer into dir.
func (f *Fetcher) extractLayer(ctx context.Context, repository, digest, dir string) error {
	blob, err := f.oci.Blob(ctx, repository, digest)
	if err != nil {
		return err
	}

	gz, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return err
	}
	defer gz.Close() //nolint:errcheck // read only

	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return err
	}

	removeStale(filepath.Dir(dir), time.Now())

	tmp, err := os.MkdirTemp(filepath.Dir(dir), "layer.tmp-")
	if err != nil {
		return err
	}

	skip := &skippedNames{windows: f.windowsNames}

	if err := untar(gz, tmp, f.limits, skip); err != nil {
		_ = os.RemoveAll(tmp)

		return fmt.Errorf("layer %s of %s: %w", digest, repository, err)
	}

	if err := f.recordAndRename(tmp, dir, skip); err != nil {
		_ = os.RemoveAll(tmp)

		if _, statErr := os.Stat(dir); statErr == nil {
			return nil // extracted meanwhile by another run
		}

		return err
	}

	return nil
}

// extract writes the tree of a commit into dir, through a directory of its
// own that is renamed into place when complete. A tree past the limits of
// the fetcher leaves nothing behind.
func (f *Fetcher) extract(r *git.Repository, commit, dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return err
	}

	removeStale(filepath.Dir(dir), time.Now())

	tmp, err := os.MkdirTemp(filepath.Dir(dir), commit[:12]+".tmp-")
	if err != nil {
		return err
	}

	skip := &skippedNames{windows: f.windowsNames}

	if err := writeTree(r, commit, tmp, f.limits, skip); err != nil {
		_ = os.RemoveAll(tmp)

		return err
	}

	if err := f.recordAndRename(tmp, dir, skip); err != nil {
		_ = os.RemoveAll(tmp)

		if _, statErr := os.Stat(dir); statErr == nil {
			return nil // extracted meanwhile by another run
		}

		return err
	}

	return nil
}

// recordAndRename records the tree written in tmp for dir, its digest and
// the names it was written without, and renames it into place.
func (f *Fetcher) recordAndRename(tmp, dir string, skip *skippedNames) error {
	digest, err := treeDigest(tmp)
	if err != nil {
		return err
	}

	if err := writeRecord(dir, treeRecord{Skipped: skip.sorted(), Digest: digest}); err != nil {
		return err
	}

	if err := os.Rename(tmp, dir); err != nil {
		return err
	}

	f.setVerified(dir)

	return nil
}

// untar writes the regular files and directories of a tar archive into
// dir, through an os.Root: no entry escapes it. It is bounded by the limits
// of the fetcher as the tree of a commit is (every entry is counted as a
// file, the bytes of a file as it unpacks). An entry whose name this
// machine can't hold is not written; skip records it.
func untar(r io.Reader, dir string, limits Limits, skip *skippedNames) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // the files are closed one by one

	tr := tar.NewReader(r)
	budget := &treeBudget{limits: limits}

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		if err := targz.CheckEntry(h); err != nil {
			return err
		}

		name := path.Clean(h.Name)

		size := int64(0)
		if h.Typeflag == tar.TypeReg {
			size = h.Size
		}

		if err := budget.file(name, size); err != nil {
			return err
		}

		if (h.Typeflag == tar.TypeDir || h.Typeflag == tar.TypeReg) && skip.skip(name) {
			continue
		}

		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o750); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := writeEntry(root, name, budget.reader(name, tr)); err != nil {
				return err
			}
		default:
			// Links and other entries are not part of a module.
		}
	}
}

// errSameName is the error of a file of a tree or a layer whose name is
// taken by another file of it: an archive that names a file twice, or a
// tree of git with two names that differ only by case (README, readme) on a
// file system that takes them for one (Windows, macOS). Such a tree can't
// be written there as it is.
var errSameName = errors.New("another file of it has this name (two names that differ only by case are one on a file system of Windows or macOS)")

// writeEntry writes a file that is not there yet: no entry writes over
// another.
func writeEntry(root *os.Root, name string, r io.Reader) error {
	if err := root.MkdirAll(path.Dir(name), 0o750); err != nil {
		return err
	}

	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s: %w", name, errSameName)
	}

	if err != nil {
		return err
	}

	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()

		return err
	}

	return f.Close()
}
