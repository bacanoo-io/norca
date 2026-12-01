// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// What leaves the cache (design 12.6). On its own, narrowly: the trees of
// the index of the global registry but the one in use (its registry
// commits hourly, and each commit read was a full copy kept for good), and
// the temporary files and directories a killed run left. On request
// (Clean, rigger cache clean): the trees of commits and layers, which are
// extracted again, or everything.

const (
	// staleAge is the age of a temporary file or directory of the cache
	// past which no run that writes it is alive: one that was killed left
	// it.
	staleAge = 24 * time.Hour
	// unusedIndexAge is how long a tree of the index that is not the one in
	// use is kept after its last use: a run that started with it may still
	// read it.
	unusedIndexAge = time.Hour
)

// isTemporary reports whether a name of the cache is of a temporary file or
// directory: a tree, a layer, a mirror or a record being written.
func isTemporary(name string) bool {
	return strings.Contains(name, ".tmp-")
}

// removeStale removes the temporary files and directories in dir older
// than staleAge, and returns how many it removed. A directory that is not
// there has none.
func removeStale(dir string, now time.Time) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}

	removed := 0

	for _, e := range entries {
		if !isTemporary(e.Name()) {
			continue
		}

		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < staleAge {
			continue
		}

		if os.RemoveAll(filepath.Join(dir, e.Name())) == nil {
			removed++
		}
	}

	return removed
}

// indexDir is the directory of the trees of the index of the global
// registry, by commit.
func (f *Fetcher) indexDir() string {
	return filepath.Join(f.cache, "index")
}

// useIndexTree records that the tree of the index in dir is in use now,
// for pruneIndex.
func useIndexTree(dir string, now time.Time) {
	_ = os.Chtimes(dir, now, now)
}

// pruneIndex removes the trees of the index but keep that were not used
// for unusedIndexAge (whenever they were, with anyAge set), with their
// records, and the stale temporaries of the index; it returns how many it
// removed.
func (f *Fetcher) pruneIndex(keep string, now time.Time, anyAge bool) int {
	dir := f.indexDir()

	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}

	removed := 0

	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || isTemporary(name) || name == keep {
			continue
		}

		info, err := e.Info()
		if err != nil || !anyAge && now.Sub(info.ModTime()) < unusedIndexAge {
			continue
		}

		if os.RemoveAll(filepath.Join(dir, name)) == nil {
			_ = os.Remove(recordPath(filepath.Join(dir, name)))
			removed++
		}
	}

	return removed + removeStale(dir, now)
}

// newestIndexTree returns the name of the tree of the index used last, ""
// for none.
func (f *Fetcher) newestIndexTree() string {
	entries, err := os.ReadDir(f.indexDir())
	if err != nil {
		return ""
	}

	var (
		newest string
		at     time.Time
	)

	for _, e := range entries {
		if !e.IsDir() || isTemporary(e.Name()) {
			continue
		}

		if info, err := e.Info(); err == nil && info.ModTime().After(at) {
			newest, at = e.Name(), info.ModTime()
		}
	}

	return newest
}

// Clean removes from the cache what is made again when it is needed, and
// returns how many entries it removed: the trees of commits and the layers
// of OCI registries, which are extracted again from the mirrors and the
// registries; the trees of the index but the one used last; and the
// temporary files of killed runs. The mirrors of repositories and the
// bundles imported are kept: without a network a version is installed
// from a bundle, and a tree is extracted again only from a mirror reached.
// With all it removes everything in the cache directory: every mirror is
// cloned again and every bundle imported again.
//
// A run of the program that uses the cache meanwhile may fail.
func (f *Fetcher) Clean(all bool) (int, error) {
	entries, err := os.ReadDir(f.cache)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}

	if err != nil {
		return 0, err
	}

	if all {
		removed := 0

		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(f.cache, e.Name())); err != nil {
				return removed, err
			}

			removed++
		}

		return removed, nil
	}

	now := time.Now()
	removed := removeStale(f.cache, now)

	for _, name := range []string{"trees", "oci"} {
		dir := filepath.Join(f.cache, name)
		if _, err := os.Stat(dir); err != nil {
			continue
		}

		if err := os.RemoveAll(dir); err != nil {
			return removed, err
		}

		removed++
	}

	removed += f.pruneIndex(f.newestIndexTree(), now, true)

	for _, name := range []string{"git", "bundles"} {
		removed += removeStale(filepath.Join(f.cache, name), now)
	}

	return removed, nil
}
