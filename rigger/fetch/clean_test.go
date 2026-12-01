// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/rigger/index"
	"github.com/bacanoo-io/norca/rigger/source"
)

// cacheEntries returns the names in a directory of the cache, sorted.
func cacheEntries(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}

	slices.Sort(names)

	return names
}

// age sets the time of a file or directory to an age back.
func age(t *testing.T, p string, d time.Duration) {
	t.Helper()

	old := time.Now().Add(-d)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
}

// The global registry commits hourly, and each commit read was a full copy
// of the index kept for good. A new tree of the index removes the others
// not used for an hour (a run that started with one may still read it).
func TestFetcher_IndexTreesRemoved(t *testing.T) {
	t.Parallel()

	cache := t.TempDir()
	first := repoOnDisk(t, map[string]string{"advisories.json": `{"advisories": []}`}, "v1")
	second := repoOnDisk(t, map[string]string{"advisories.json": `{"advisories": []}` + "\n"}, "v1")

	f := New(cache)
	f.SetGlobalRegistry("file://" + filepath.ToSlash(first))

	if _, err := f.readIndex(t.Context()); err != nil {
		t.Fatal(err)
	}

	indexDir := filepath.Join(cache, "index")
	old := cacheEntries(t, indexDir)

	for _, name := range old {
		age(t, filepath.Join(indexDir, name), 2*time.Hour)
	}

	// A tree used a minute ago stays.
	recent := filepath.Join(indexDir, "0123456789abcdef0123456789abcdef01234567")
	if err := os.Mkdir(recent, 0o750); err != nil {
		t.Fatal(err)
	}

	age(t, recent, time.Minute)

	g := New(cache)
	g.SetGlobalRegistry("file://" + filepath.ToSlash(second))

	if _, err := g.readIndex(t.Context()); err != nil {
		t.Fatal(err)
	}

	got := cacheEntries(t, indexDir)
	for _, name := range old {
		if slices.Contains(got, name) {
			t.Errorf("the index tree %s of an earlier commit is kept: %v", name, got)
		}
	}

	if !slices.Contains(got, filepath.Base(recent)) || len(got) != 3 {
		t.Errorf("the index has %v, want the new tree, its record and the one used a minute ago", got)
	}
}

// A run that was killed left its temporary directories in the cache; the
// next extraction beside them removes those of a day ago, not those of a
// run that may be writing now.
func TestFetcher_StaleTemporariesRemoved(t *testing.T) {
	t.Parallel()

	repo := repoOnDisk(t, map[string]string{webMetadata: emptyModule}, webTag)
	f := New(t.TempDir())
	parent := filepath.Dir(f.TreeDir(repo, "0123456789abcdef0123456789abcdef01234567"))

	stale, fresh := filepath.Join(parent, "0123456789ab.tmp-1"), filepath.Join(parent, "0123456789ab.tmp-2")
	for _, dir := range []string{stale, fresh} {
		if err := os.MkdirAll(filepath.Join(dir, "modules"), 0o750); err != nil {
			t.Fatal(err)
		}
	}

	age(t, stale, 25*time.Hour)

	if _, err := f.Fetch(t.Context(), source.Request{Kind: source.KindGit, Repository: repo, Path: webPath, Ref: webTag}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(stale); err == nil {
		t.Error("the temporary directory of a day ago is kept")
	}

	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("the temporary directory of a run that may be writing it was removed: %v", err)
	}
}

// rigger cache clean removes what is extracted again from the mirrors and
// the registries, and keeps the mirrors and the bundles; with all it
// removes everything.
func TestFetcher_Clean(t *testing.T) {
	t.Parallel()

	repo := repoOnDisk(t, map[string]string{webMetadata: emptyModule}, webTag)

	for _, all := range []bool{false, true} {
		cache := t.TempDir()
		f := New(cache)

		if _, err := f.Fetch(t.Context(), source.Request{Kind: source.KindGit, Repository: repo, Path: webPath, Ref: webTag}); err != nil {
			t.Fatal(err)
		}

		for _, dir := range []string{"git/abc.git", "bundles/k/c/d", "oci/k/layer", "index/0123456789abcdef0123456789abcdef01234567"} {
			if err := os.MkdirAll(filepath.Join(cache, filepath.FromSlash(dir)), 0o750); err != nil {
				t.Fatal(err)
			}
		}

		removed, err := New(cache).Clean(all)
		if err != nil {
			t.Fatal(err)
		}

		want := []string{"bundles", "git", "index"}
		if all {
			want = []string{}
		}

		if got := cacheEntries(t, cache); !slices.Equal(got, want) || removed == 0 {
			t.Errorf("Clean(%v) removed %d and left %v, want %v", all, removed, got, want)
		}
	}
}

// A run reads the tree of the index it started with for as long as it runs
// (a server, for days): each read of the index marks the tree used, so
// that another run that prunes the trees not used for an hour keeps it
// (review 2026-12-01 round 2 C8).
func TestFetcher_IndexTreeInUseKept(t *testing.T) {
	t.Parallel()

	cache := t.TempDir()
	first := repoOnDisk(t, map[string]string{index.AdvisoriesFile: `{"advisories": []}`}, "v1")
	second := repoOnDisk(t, map[string]string{index.AdvisoriesFile: `{"advisories": []}` + "\n"}, "v1")

	f := New(cache)
	f.SetGlobalRegistry("file://" + filepath.ToSlash(first))

	if _, err := f.readIndex(t.Context()); err != nil {
		t.Fatal(err)
	}

	indexDir := filepath.Join(cache, "index")
	trees := cacheEntries(t, indexDir)

	// Two hours later the run reads the index again.
	for _, name := range trees {
		age(t, filepath.Join(indexDir, name), 2*time.Hour)
	}

	if _, err := f.readIndex(t.Context()); err != nil {
		t.Fatal(err)
	}

	g := New(cache)
	g.SetGlobalRegistry("file://" + filepath.ToSlash(second))

	if _, err := g.readIndex(t.Context()); err != nil {
		t.Fatal(err)
	}

	got := cacheEntries(t, indexDir)
	for _, name := range trees {
		if !slices.Contains(got, name) {
			t.Errorf("the index tree %s that a run reads was removed with its record: %v", name, got)
		}
	}

	if len(got) <= len(trees) {
		t.Errorf("the index has %v, want the tree in use and the new one", got)
	}
}
