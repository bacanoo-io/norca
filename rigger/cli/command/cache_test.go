// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// rigger cache clean removes the extracted trees and keeps the mirrors and
// the bundles; --all removes everything in the cache.
//
//nolint:paralleltest // the cache is the environment of the program (t.Setenv)
func TestRun_CacheClean(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("RIGGER_CACHE_DIR", cache)

	for _, dir := range []string{"trees/k/c", "oci/k/l", "git/m.git", "bundles/k/c/d"} {
		if err := os.MkdirAll(filepath.Join(cache, filepath.FromSlash(dir)), 0o750); err != nil {
			t.Fatal(err)
		}
	}

	left := func() []string {
		entries, err := os.ReadDir(cache)
		if err != nil {
			t.Fatal(err)
		}

		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}

		return names
	}

	riggerRun(t, exitOK, []string{"removed 2 entries of the cache " + cache}, "cache", "clean")

	if got := left(); !slices.Equal(got, []string{"bundles", "git"}) {
		t.Errorf("rigger cache clean left %v, want the mirrors and the bundles", got)
	}

	riggerRun(t, exitOK, []string{"removed 2 entries of the cache " + cache}, "cache", "clean", "--all")

	if got := left(); len(got) > 0 {
		t.Errorf("rigger cache clean --all left %v", got)
	}

	riggerRunErr(t, "takes no arguments", "cache", "clean", "extra")
}
