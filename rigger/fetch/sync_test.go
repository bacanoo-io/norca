// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/source"
)

// A repository on the local file system: Sync gives the commit of its
// default branch; Checkout and TagsAt read it at a commit, the versions of
// that commit and none made after it.
func TestSync_LocalRepository(t *testing.T) {
	t.Parallel()

	dir, first, second := testRepo(t)
	f := New(t.TempDir())
	ctx := context.Background()

	commit, err := f.Sync(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}

	if commit != second {
		t.Errorf("Sync() = %s, want the head %s", commit, second)
	}

	checkTagsAt(t, f, dir, first, webTag)
	checkTagsAt(t, f, dir, second, "web/v1.0.0 web/v1.1.0")

	tree, err := f.Checkout(ctx, dir, first)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(tree, "modules", "web", "metadata.hcl"))
	if err != nil || !strings.Contains(string(data), `"1.0.0"`) {
		t.Errorf("the tree of the first commit has %q (%v), want version 1.0.0", data, err)
	}

	missing := strings.Repeat("0", 40)
	if _, err := f.Checkout(ctx, dir, missing); !errors.Is(err, ErrNoCommit) {
		t.Errorf("Checkout() of a missing commit = %v, want ErrNoCommit", err)
	}

	if _, err := f.Checkout(ctx, dir, "main"); err == nil {
		t.Error("a ref that is not a commit was checked out")
	}
}

// A commit is named by its full hash and nothing else. go-git keeps the
// first forty digits of a longer text: the commit they name is not the
// commit of the text, and its tree is not extracted once more under each
// such name.
func TestFetcher_CommitIsAFullHash(t *testing.T) {
	t.Parallel()

	dir, first, _ := testRepo(t)

	tests := []struct {
		name   string
		commit string
	}{
		{name: "the length of SHA-256", commit: first + strings.Repeat("0", 24)},
		{name: "a digit more", commit: first + "0"},
		{name: "some digits more", commit: first + "abcdef"},
		{name: "a digit less", commit: first[:39]},
		{name: "capitals", commit: strings.ToUpper(first)},
		{name: "no hex", commit: first[:38] + "zz"},
		{name: "a branch", commit: "main"},
		{name: "empty", commit: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := New(t.TempDir())

			for name, repository := range map[string]string{"a directory": dir, "a URL": noNetwork} {
				tree, err := f.Checkout(t.Context(), repository, tt.commit)
				if !errors.Is(err, errCommit) {
					t.Errorf("Checkout() of %s = %q, %v; want errCommit", name, tree, err)
				}

				tags, err := f.TagsAt(t.Context(), repository, tt.commit, "web/v")
				if !errors.Is(err, errCommit) {
					t.Errorf("TagsAt() of %s = %v, %v; want errCommit", name, tags, err)
				}
			}

			if entries, _ := os.ReadDir(filepath.Join(f.cache, "trees")); len(entries) > 0 {
				t.Errorf("%d trees were extracted", len(entries))
			}
		})
	}

	// The cache serves what a lock file pins by a full hash only, SHA-1 or
	// SHA-256 (the commit of a bundle).
	f := New(t.TempDir())

	for commit, served := range map[string]bool{
		strings.Repeat("a", 40): true, strings.Repeat("a", 64): true, strings.Repeat("a", 41): false, strings.Repeat("a", 63): false,
	} {
		write(t, filepath.Join(f.TreeDir(noNetwork, commit), testDir, "metadata.hcl"), emptyModule)

		if _, ok := f.cachedTree(source.Request{Repository: noNetwork, Commit: commit, Path: testDir}); ok != served {
			t.Errorf("cachedTree() of a commit of %d digits = %v, want %v", len(commit), ok, served)
		}
	}
}

// A repository on a URL is read from its mirror as it is: a commit the
// mirror has needs no fetch; one it lacks makes it fetch once.
func TestSync_Mirror(t *testing.T) {
	t.Parallel()

	src, first, second := testRepo(t)
	f := New(t.TempDir())
	ctx := context.Background()

	// The address of the registry; its mirror fetches from its origin, the
	// repository src, as a mirror made by an earlier sync does.
	const remote = "registry.invalid/acme/modules"

	if _, err := f.updateMirror(ctx, src, f.mirrorDir(remote), nil); err != nil {
		t.Fatal(err)
	}

	checkTagsAt(t, f, remote, first, webTag)

	if _, err := f.Checkout(ctx, remote, second); err != nil {
		t.Fatalf("a commit of the mirror: %v", err)
	}

	// A commit made after the mirror: Checkout fetches it once; TagsAt at
	// the earlier commit does not see the tag made on it.
	third := commitTo(t, src, "1.2.0", "web/v1.2.0")

	if _, err := f.Checkout(ctx, remote, third); err != nil {
		t.Fatalf("a commit made after the mirror: %v", err)
	}

	checkTagsAt(t, f, remote, second, "web/v1.0.0 web/v1.1.0")
	checkTagsAt(t, f, remote, third, "web/v1.0.0 web/v1.1.0 web/v1.2.0")

	// A commit no one has.
	if _, err := f.Checkout(ctx, remote, strings.Repeat("1", 40)); !errors.Is(err, ErrNoCommit) {
		t.Errorf("Checkout() of a commit no one has = %v, want ErrNoCommit", err)
	}

	// Sync fetches again and gives the head.
	fourth := commitTo(t, src, "1.3.0", "")

	commit, err := f.Sync(ctx, remote)
	if err != nil {
		t.Fatal(err)
	}

	if commit != fourth {
		t.Errorf("Sync() = %s, want the new head %s", commit, fourth)
	}

	// A version tagged after the mirror was fetched in this run is fetched
	// once more by its tag, as a server installs it.
	fifth := commitTo(t, src, "1.4.0", "web/v1.4.0")

	_, got, err := f.Tree(ctx, remote, "web/v1.4.0")
	if err != nil {
		t.Fatalf("a version tagged after the mirror was fetched: %v", err)
	}

	if got != fifth {
		t.Errorf("Tree() commit = %s, want %s", got, fifth)
	}

	if _, _, err := f.Tree(ctx, remote, "web/v9.9.9"); err == nil {
		t.Error("a tag no one has was found")
	}
}

// CachedCheckout reads only what the fetcher has: a tree extracted
// earlier, the mirror of a repository on a URL. It fetches nothing, not a
// repository without a mirror and not a commit the mirror lacks.
func TestFetcher_CachedCheckout(t *testing.T) {
	t.Parallel()

	src, first, _ := testRepo(t)
	f := New(t.TempDir())

	const remote = "registry.invalid/acme/modules"

	tree := checkCachedMirror(t, f, src, remote, first)

	// The tree extracted is served without the mirror.
	if err := os.RemoveAll(f.mirrorDir(remote)); err != nil {
		t.Fatal(err)
	}

	if got, ok, err := f.CachedCheckout(t.Context(), remote, first); !ok || err != nil || got != tree {
		t.Errorf("CachedCheckout() of the tree extracted = %q, %v, %v; want %q", got, ok, err, tree)
	}
}

// checkCachedMirror checks CachedCheckout of a repository on a URL before
// and after its mirror is made from src, and returns the tree of first.
func checkCachedMirror(t *testing.T, f *Fetcher, src, remote, first string) string {
	t.Helper()

	if dir, ok, err := f.CachedCheckout(t.Context(), remote, first); ok || err != nil {
		t.Fatalf("CachedCheckout() without a mirror = %q, %v, %v; want nothing", dir, ok, err)
	}

	if _, err := os.Stat(f.mirrorDir(remote)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("CachedCheckout() made a mirror: %v", err)
	}

	if _, err := f.updateMirror(t.Context(), src, f.mirrorDir(remote), nil); err != nil {
		t.Fatal(err)
	}

	tree, ok, err := f.CachedCheckout(t.Context(), remote, first)
	if !ok || err != nil {
		t.Fatalf("CachedCheckout() of a commit of the mirror = %v, %v", ok, err)
	}

	if data, err := os.ReadFile(filepath.Join(tree, "modules", "web", "metadata.hcl")); err != nil || !strings.Contains(string(data), `"1.0.0"`) {
		t.Errorf("the tree of the first commit has %q (%v), want version 1.0.0", data, err)
	}

	later := commitTo(t, src, "1.2.0", "web/v1.2.0")
	if _, ok, err := f.CachedCheckout(t.Context(), remote, later); ok || err != nil {
		t.Errorf("CachedCheckout() of a commit the mirror lacks = %v, %v; want nothing", ok, err)
	}

	mirror, err := git.PlainOpen(f.mirrorDir(remote))
	if err != nil {
		t.Fatal(err)
	}

	if hasCommit(mirror, later) {
		t.Error("CachedCheckout() fetched the commit the mirror lacked")
	}

	return tree
}

// CachedCheckout reads a repository on the local file system in place.
func TestFetcher_CachedCheckoutLocal(t *testing.T) {
	t.Parallel()

	src, _, second := testRepo(t)
	f := New(t.TempDir())

	if _, ok, err := f.CachedCheckout(t.Context(), src, second); !ok || err != nil {
		t.Errorf("CachedCheckout() of a repository on the local file system = %v, %v", ok, err)
	}
}

// TaggedFiles reads the files of a commit when the tag names that commit,
// and reads them as an extract of the commit has them: every directory of
// the commit, not that of a module only. They are not read once
// TaggedFiles returns, which returns the error of the read.
func TestFetcher_TaggedFiles(t *testing.T) {
	t.Parallel()

	dir, first, second := testRepo(t)
	f := New(t.TempDir())
	ctx := t.Context()

	tree, err := f.Checkout(ctx, dir, second)
	if err != nil {
		t.Fatal(err)
	}

	var (
		got  map[string]string
		kept fs.FS
	)

	ok, err := f.TaggedFiles(ctx, dir, "web/v1.1.0", second, func(files fs.FS) error {
		got, kept = treeFiles(t, files, "."), files

		return nil
	})
	if !ok || err != nil {
		t.Fatalf("TaggedFiles() of the commit of the tag = %v, %v", ok, err)
	}

	if want := treeFiles(t, TreeFS(tree), "."); !maps.Equal(got, want) {
		t.Errorf("TaggedFiles() = %v, the extract of the commit has %v", got, want)
	}

	if _, err := kept.Open(webMetadata); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Open() after TaggedFiles() returned = %v, want fs.ErrClosed", err)
	}

	readErr := errors.New("read failed")
	if ok, err := f.TaggedFiles(ctx, dir, webTag, first, func(fs.FS) error { return readErr }); !ok || !errors.Is(err, readErr) {
		t.Errorf("TaggedFiles() whose read fails = %v, %v; want true and the error of read", ok, err)
	}
}

// TaggedFiles has nothing of a commit its tag does not name, of a tag the
// repository does not have, and of a repository the fetcher does not have.
func TestFetcher_TaggedFilesNothing(t *testing.T) {
	t.Parallel()

	dir, first, second := testRepo(t)
	f := New(t.TempDir())
	ctx := t.Context()

	for _, tt := range []struct{ name, tag, commit string }{
		{name: "another commit", tag: webTag, commit: second},
		{name: "no such tag", tag: "web/v9.9.9", commit: first},
	} {
		if ok, err := f.TaggedFiles(ctx, dir, tt.tag, tt.commit, notCalled(t)); ok || err != nil {
			t.Errorf("TaggedFiles() of %s = %v, %v; want nothing", tt.name, ok, err)
		}
	}

	const remote = "registry.invalid/acme/modules"

	if ok, err := f.TaggedFiles(ctx, remote, webTag, first, notCalled(t)); ok || err != nil {
		t.Errorf("TaggedFiles() without a mirror = %v, %v; want nothing", ok, err)
	}

	if _, err := os.Stat(f.mirrorDir(remote)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("TaggedFiles() made a mirror: %v", err)
	}
}

// A module that calls a local child outside its directory (../lib) loads
// from the files TaggedFiles reads, with the digest it has in an extract of
// the commit: the digest a fetch of the version by its name gives.
func TestFetcher_TaggedFilesOutsideDir(t *testing.T) {
	t.Parallel()

	repo := repoOnDisk(t, map[string]string{
		webMetadata:                     "module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n",
		"modules/web/modules.hcl":       "module \"lib\" {\n  source = \"../lib\"\n}\n",
		"modules/lib/metadata.hcl":      "module {\n  name    = \"lib\"\n  version = \"0.1.0\"\n}\n",
		"modules/lib/files/notes.txt":   "lib a\n",
		"modules/other/files/notes.txt": "not of the module\n",
	}, webTag)

	commit := tagged(t, repo, webTag)
	f := New(t.TempDir())

	tree, err := f.Checkout(t.Context(), repo, commit)
	if err != nil {
		t.Fatal(err)
	}

	want := moduleDigest(t, TreeFS(tree), webPath)

	var got string

	ok, err := f.TaggedFiles(t.Context(), repo, webTag, commit, func(files fs.FS) error {
		got = moduleDigest(t, files, webPath)

		return nil
	})
	if !ok || err != nil {
		t.Fatalf("TaggedFiles() = %v, %v", ok, err)
	}

	if got != want {
		t.Errorf("the digest of the module of TaggedFiles() = %s, of the extract %s", got, want)
	}
}

// TaggedFiles reads no more than the limits of the fetcher let an extract
// of the commit have: past them the error is that of the limit.
func TestFetcher_TaggedFilesLimits(t *testing.T) {
	t.Parallel()

	repo := repoOnDisk(t, map[string]string{
		webMetadata:         emptyModule,
		"modules/web/a.hcl": "a\n",
		"modules/web/b.hcl": "b\n",
	}, webTag)

	commit := tagged(t, repo, webTag)
	f := New(t.TempDir())
	f.SetLimits(Limits{TreeFiles: 2})

	ok, err := f.TaggedFiles(t.Context(), repo, webTag, commit, func(files fs.FS) error {
		for _, name := range []string{webMetadata, "modules/web/a.hcl"} {
			if _, err := fs.ReadFile(files, name); err != nil {
				t.Errorf("ReadFile(%s) within the limits = %v", name, err)
			}
		}

		if _, err := fs.ReadFile(files, "modules/web/b.hcl"); !errors.Is(err, ErrTreeTooLarge) {
			t.Errorf("ReadFile() past the limits = %v, want ErrTreeTooLarge", err)
		}

		if _, err := fs.ReadFile(files, webMetadata); !errors.Is(err, ErrTreeTooLarge) {
			t.Errorf("ReadFile() after the limits were passed = %v, want ErrTreeTooLarge", err)
		}

		return nil
	})
	if ok || !errors.Is(err, ErrTreeTooLarge) {
		t.Errorf("TaggedFiles() past the limits = %v, %v; want ErrTreeTooLarge", ok, err)
	}
}

// A tag that names no commit is not a version: TaggedFiles has nothing for
// it, as for a tag that is not there, and no error.
func TestFetcher_TaggedFilesNoCommit(t *testing.T) {
	t.Parallel()

	dir, first, _ := testRepo(t)

	r, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}

	c, err := r.CommitObject(plumbing.NewHash(first))
	if err != nil {
		t.Fatal(err)
	}

	inner, err := r.CreateTag("web/inner", c.Hash, &git.CreateTagOptions{Tagger: testAuthor(), Message: "inner"})
	if err != nil {
		t.Fatal(err)
	}

	tagFile(t, dir, first, webMetadata, "blob/v1.0.0")

	for _, tt := range []struct {
		tag    string
		target plumbing.Hash
		opts   *git.CreateTagOptions
	}{
		{tag: "tag/v1.0.0", target: inner.Hash(), opts: &git.CreateTagOptions{Tagger: testAuthor(), Message: "a tag of a tag"}},
		{tag: "tree/v1.0.0", target: c.TreeHash},
		{tag: "tree/v1.0.1", target: c.TreeHash, opts: &git.CreateTagOptions{Tagger: testAuthor(), Message: "a tag of a tree"}},
		{tag: "blob/v1.0.0"},
	} {
		if !tt.target.IsZero() {
			if _, err := r.CreateTag(tt.tag, tt.target, tt.opts); err != nil {
				t.Fatal(err)
			}
		}

		if ok, err := New(t.TempDir()).TaggedFiles(t.Context(), dir, tt.tag, first, notCalled(t)); ok || err != nil {
			t.Errorf("TaggedFiles() of %s = %v, %v; want nothing", tt.tag, ok, err)
		}
	}
}

// TaggedFiles leaves out the names this machine can't hold, as an extract
// does: the directory that holds one fails on it.
func TestFetcher_TaggedFilesSkipped(t *testing.T) {
	t.Parallel()

	repo := repoOnDisk(t, map[string]string{
		webMetadata:                emptyModule,
		"modules/web/files/aux":    "device\n",
		"modules/web/files/app.ok": "a\n",
	}, webTag)

	f := New(t.TempDir())
	f.windowsNames = true

	ok, err := f.TaggedFiles(t.Context(), repo, webTag, tagged(t, repo, webTag), func(files fs.FS) error {
		if _, err := fs.ReadDir(files, "modules/web/files"); !errors.Is(err, ErrNameNotHeld) {
			t.Errorf("ReadDir() of the directory of the name = %v, want ErrNameNotHeld", err)
		}

		if _, err := fs.ReadFile(files, "modules/web/files/aux"); !errors.Is(err, ErrNameNotHeld) {
			t.Errorf("ReadFile() of the name = %v, want ErrNameNotHeld", err)
		}

		if _, err := fs.ReadFile(files, webMetadata); err != nil {
			t.Errorf("ReadFile() of the metadata = %v", err)
		}

		return nil
	})
	if !ok || err != nil {
		t.Fatalf("TaggedFiles() = %v, %v", ok, err)
	}
}

// tagged is the commit the tag names in the repository in dir.
func tagged(t *testing.T, dir, tag string) string {
	t.Helper()

	r, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}

	commit, err := tagCommit(r, tag)
	if err != nil {
		t.Fatal(err)
	}

	return commit
}

// notCalled is a read of TaggedFiles that fails the test when it is called.
func notCalled(t *testing.T) func(fs.FS) error {
	t.Helper()

	return func(fs.FS) error {
		t.Error("TaggedFiles() read files it has nothing of")

		return nil
	}
}

// moduleDigest is the digest of the module in dir of fsys.
func moduleDigest(t *testing.T, fsys fs.FS, dir string) string {
	t.Helper()

	m, diags := lang.LoadAt(t.Context(), fsys, dir, lang.Limits{ModuleBytes: 1 << 20, FileBytes: 1 << 20})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	digest, err := lang.Digest(m)
	if err != nil {
		t.Fatal(err)
	}

	return digest
}

// treeFiles are the files under dir of a tree and their content.
func treeFiles(t *testing.T, fsys fs.FS, dir string) map[string]string {
	t.Helper()

	out := map[string]string{}

	err := fs.WalkDir(fsys, dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		data, err := fs.ReadFile(fsys, name)
		out[name] = string(data)

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	return out
}

// commitTo commits a new version of modules/web to the repository in dir
// and tags it when tag is not empty; it returns the commit.
func commitTo(t *testing.T, dir, version, tag string) string {
	t.Helper()

	r, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}

	wt, err := r.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(dir, "modules", "web", "metadata.hcl"), "module \"web\" {\n  version = \""+version+"\"\n}\n")

	if _, err := wt.Add("modules"); err != nil {
		t.Fatal(err)
	}

	sig := &object.Signature{Name: "test", Email: "test@example.com", When: time.Unix(1700000100, 0)}

	h, err := wt.Commit("web "+version, &git.CommitOptions{Author: sig})
	if err != nil {
		t.Fatal(err)
	}

	if tag != "" {
		if _, err := r.CreateTag(tag, h, nil); err != nil {
			t.Fatal(err)
		}
	}

	return h.String()
}

func checkTagsAt(t *testing.T, f *Fetcher, repository, commit, want string) {
	t.Helper()

	tags, err := f.TagsAt(context.Background(), repository, commit, "web/v")
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(tags))
	for _, tag := range tags {
		names = append(names, tag.Name)
	}

	if got := strings.Join(names, " "); got != want {
		t.Errorf("TagsAt(%s) = %q, want %q", commit[:8], got, want)
	}
}

// Requests that miss the same commit at once fetch the mirror once: each
// waits for the fetch before it and finds the commit there.
func TestFetcher_CheckoutMissesFetchOnce(t *testing.T) {
	t.Parallel()

	src, _, second := testRepo(t)

	origin, err := url.Parse(servedOverHTTP(t, src))
	if err != nil {
		t.Fatal(err)
	}

	var fetches atomic.Int32

	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: origin.Scheme, Host: origin.Host})
	counting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/info/refs") {
			fetches.Add(1)
		}

		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(counting.Close)

	remote := counting.URL + origin.Path
	f := New(t.TempDir())

	const requests = 8

	var wg sync.WaitGroup

	errs := make(chan error, requests)

	for range requests {
		wg.Go(func() {
			_, err := f.Checkout(t.Context(), remote, second)
			errs <- err
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Errorf("Checkout() = %v", err)
		}
	}

	if n := fetches.Load(); n != 1 {
		t.Errorf("%d requests that missed the commit fetched %d times, want once", requests, n)
	}
}

// A fetch of a missing commit that failed is the answer for missRetry: the
// requests after it are not dialled again; then it is.
func TestFetcher_CheckoutMissFailedKept(t *testing.T) {
	t.Parallel()

	const again = "not fetched again"

	f := New(t.TempDir())
	remote := "http://127.0.0.1:1/acme/modules"
	commit := strings.Repeat("1", 40)

	_, first := f.Checkout(t.Context(), remote, commit)
	if !unreachable(t.Context(), first) || strings.Contains(first.Error(), again) {
		t.Fatalf("Checkout() = %v, want the dial that failed", first)
	}

	_, second := f.Checkout(t.Context(), remote, commit)
	if !unreachable(t.Context(), second) || !strings.Contains(second.Error(), again) {
		t.Errorf("Checkout() once more = %v, want the error of the first fetch, not dialled again", second)
	}

	dir := f.mirrorDir(remote)

	f.mu.Lock()
	missed := f.missed[dir]
	missed.at = missed.at.Add(-missRetry)
	f.missed[dir] = missed
	f.mu.Unlock()

	if _, later := f.Checkout(t.Context(), remote, commit); later == nil || strings.Contains(later.Error(), again) {
		t.Errorf("Checkout() after %s = %v, want it dialled again", missRetry, later)
	}
}

// Reaches reads the history of a repository as the fetcher has it: a
// commit reaches itself and the commits before it, not one after it nor
// one that is not there.
func TestFetcher_Reaches(t *testing.T) {
	t.Parallel()

	dir, first, second := testRepo(t)
	f := New(t.TempDir())

	for _, tt := range []struct {
		name, from, commit string
		expected           bool
	}{
		{name: "itself", from: first, commit: first, expected: true},
		{name: "a commit before", from: second, commit: first, expected: true},
		{name: "a commit after", from: first, commit: second},
		{name: "a commit that is not there", from: second, commit: strings.Repeat("1", 40)},
	} {
		got, err := f.Reaches(t.Context(), dir, tt.from, tt.commit)
		if err != nil || got != tt.expected {
			t.Errorf("Reaches() of %s = %v, %v; want %v", tt.name, got, err, tt.expected)
		}
	}

	if got, err := f.Reaches(t.Context(), "registry.invalid/acme/modules", second, first); got || err != nil {
		t.Errorf("Reaches() without a mirror = %v, %v; want false", got, err)
	}
}
