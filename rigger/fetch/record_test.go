// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/rigger/source"
)

// A tree of the cache is checked on use (design 12.6) also when no lock
// pins its digest: the digest recorded at its extraction is compared, and
// a tree that changed since (a file corrupted, a copy cut short) is
// extracted again where the repository can be read, and not served where
// it can't.
func TestFetcher_CachedTreeChecked(t *testing.T) {
	t.Parallel()

	const cfg = "modules/web/files/app.cfg"

	repo := repoOnDisk(t, map[string]string{"modules/web/metadata.hcl": "module {}\n", cfg: "original\n"}, "web/v1.0.0")
	cache := t.TempDir()
	req := source.Request{Kind: source.KindGit, Repository: repo, Path: "modules/web", Ref: "web/v1.0.0"}

	fetched, err := New(cache).Fetch(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	tree := New(cache).TreeDir(repo, fetched.Origin.Commit)
	file := filepath.Join(tree, filepath.FromSlash(cfg))

	if err := os.WriteFile(file, []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	again, err := New(cache).Fetch(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	if data, err := fs.ReadFile(again.FS, cfg); err != nil || string(data) != "original\n" {
		t.Errorf("the next run read %q (%v), want the tree extracted again: %q", data, err, "original\n")
	}

	// Without the repository, a tree that changed is not served.
	locked := req
	locked.Commit = fetched.Origin.Commit

	for name, change := range map[string]func() error{
		"a file corrupted": func() error { return os.WriteFile(file, []byte("changed\n"), 0o600) },
		"a file missing":   func() error { return os.Remove(file) },
	} {
		if err := change(); err != nil {
			t.Fatal(err)
		}

		if _, ok := New(cache).cachedTree(locked); ok {
			t.Errorf("%s: cachedTree() served the tree", name)
		}

		if _, err := New(cache).Fetch(t.Context(), req); err != nil {
			t.Fatal(err) // extracted again for the next case
		}
	}
}
