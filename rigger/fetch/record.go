// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// A tree of the cache is checked on use (design 12.6): its digest, over
// the names and the contents of all its files, is recorded at its
// extraction (treeRecord.Digest) and compared before the first use of each
// run. This catches a tree that changed since it was written (a file
// corrupted, a copy cut short); it does not protect against a writer of the
// cache, who can write the record too. Against that the digest a lock file
// records and the signatures protect.

// errTreeChanged is the error of a tree of the cache that is not what was
// extracted.
var errTreeChanged = errors.New("the tree in the cache is not what was extracted (its digest changed)")

// treeDigest is the digest of the files of the tree in dir: a line of the
// name and the SHA-256 of each regular file, in the order of the names.
// Any other entry than a file or a directory is an error: none is written.
func treeDigest(dir string) (string, error) {
	fsys := os.DirFS(dir)
	h := sha256.New()

	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("%s: %w: not a regular file", p, errTreeChanged)
		}

		f, err := fsys.Open(p)
		if err != nil {
			return err
		}
		defer f.Close() //nolint:errcheck // read only

		sum := sha256.New()
		if _, err := io.Copy(sum, f); err != nil {
			return err
		}

		_, err = fmt.Fprintf(h, "%s\x00%s\n", p, hex.EncodeToString(sum.Sum(nil)))

		return err
	})
	if err != nil {
		return "", err
	}

	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// checkTree reports whether the tree in dir is what was extracted, by its
// record; it is checked once per run. A tree without a record, of a rigger
// before records, is taken as it is, as that rigger took it, and gets its
// record now.
func (f *Fetcher) checkTree(dir string) (treeRecord, bool) {
	rec, err := readRecord(dir)
	if err != nil {
		return rec, false
	}

	if f.isVerified(dir) {
		return rec, true
	}

	got, err := treeDigest(dir)
	if err != nil {
		return rec, false
	}

	switch rec.Digest {
	case got:
	case "":
		rec.Digest = got
		if err := writeRecord(dir, rec); err != nil {
			return rec, false
		}
	default:
		return rec, false
	}

	f.setVerified(dir)

	return rec, true
}

// cachedFS returns the files of the tree of the cache in dir when it is
// there and is what was extracted; else it removes what is there, to be
// extracted again, and ok is false.
func (f *Fetcher) cachedFS(dir string) (fs.FS, bool) {
	if _, err := os.Stat(dir); err != nil {
		return nil, false
	}

	rec, ok := f.checkTree(dir)
	if !ok {
		_ = os.RemoveAll(dir)
		_ = os.Remove(recordPath(dir))

		return nil, false
	}

	return treeFS(dir, rec), true
}

// offlineFS returns the files of the tree of the cache in dir for a run
// that can't extract it again: not when it changed since it was extracted.
func (f *Fetcher) offlineFS(dir string) (fs.FS, bool) {
	rec, ok := f.checkTree(dir)
	if !ok {
		return nil, false
	}

	return treeFS(dir, rec), true
}

// isVerified reports whether the tree in dir was checked in this run.
func (f *Fetcher) isVerified(dir string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.verified[dir]
}

// setVerified records that the tree in dir was checked, or extracted, in
// this run.
func (f *Fetcher) setVerified(dir string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.verified == nil {
		f.verified = map[string]bool{}
	}

	f.verified[dir] = true
}
