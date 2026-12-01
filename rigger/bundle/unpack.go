// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bundle

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/internal/readlimit"
	"github.com/bacanoo-io/norca/rigger/internal/targz"
)

// The program reads a bundle from a file, which may be large: Unpack writes
// its files to a directory entry by entry, and ReadManifest reads only its
// manifest, so neither holds the files of a bundle in memory as Read does.

// ReadManifest reads the manifest of a bundle, its first entry, and
// nothing after it.
func ReadManifest(r io.Reader) (*Manifest, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBundle, err)
	}
	defer gz.Close() //nolint:errcheck // read only

	tr := tar.NewReader(gz)

	h, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBundle, err)
	}

	if h.Name != manifestName {
		return nil, fmt.Errorf("%w: the first entry is %q, not the manifest", ErrBundle, h.Name)
	}

	return readManifest(tr, h)
}

// readManifest reads the manifest of the entry h of r.
func readManifest(r io.Reader, h *tar.Header) (*Manifest, error) {
	if err := targz.CheckEntry(h); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBundle, err)
	}

	data, err := readlimit.ReadAll(r, maxFileBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: entry %q: %w", ErrBundle, h.Name, err)
	}

	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBundle, err)
	}

	if m.Format != format {
		return nil, fmt.Errorf("%w: no manifest of format %d", ErrBundle, format)
	}

	return &m, nil
}

// Unpack reads a bundle as ReadBounded does, with its bounds, and writes
// the files of each commit into dir/<commit>/ (dir is made; it should be
// new) as it reads them, through an os.Root. It returns the manifest; the
// tree of a module is then made with ModuleTree.
func Unpack(r io.Reader, dir string, maxBytes int64) (*Manifest, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBundle, err)
	}
	defer gz.Close() //nolint:errcheck // read only

	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close() //nolint:errcheck // the files are closed one by one

	lr := &io.LimitedReader{R: gz, N: readlimit.Limit(maxBytes)}
	tr := tar.NewReader(lr)
	tooLarge := fmt.Errorf("%w (%d bytes)", ErrTooLarge, maxBytes)

	var manifest *Manifest

	sizes := map[string]map[string]int64{}

	for {
		h, err := tr.Next()

		switch {
		case lr.N <= 0:
			return nil, tooLarge
		case errors.Is(err, io.EOF):
			return manifest, checkManifest(manifest, sizes, maxBytes)
		case err != nil:
			return nil, fmt.Errorf("%w: %w", ErrBundle, err)
		}

		if h.Name == manifestName {
			if manifest, err = readManifest(tr, h); err != nil {
				return nil, err
			}

			continue
		}

		n, err := unpackEntry(root, tr, h)

		if lr.N <= 0 {
			return nil, tooLarge
		}

		if err != nil {
			return nil, err
		}

		commit, p, _ := entryPath(h.Name)
		if sizes[commit] == nil {
			sizes[commit] = map[string]int64{}
		}

		sizes[commit][p] = n
	}
}

// unpackEntry writes a file of a commit of a bundle to commit/path in
// root, at most maxFileBytes of it, and returns its size.
func unpackEntry(root *os.Root, r io.Reader, h *tar.Header) (int64, error) {
	if err := targz.CheckEntry(h); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrBundle, err)
	}

	commit, p, err := entryPath(h.Name)
	if err != nil {
		return 0, err
	}

	name := path.Join(commit, p)
	if err := root.MkdirAll(path.Dir(name), 0o750); err != nil {
		return 0, err
	}

	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return 0, err
	}

	n, err := io.Copy(f, io.LimitReader(r, maxFileBytes+1))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}

	switch {
	case err != nil:
		return 0, err
	case n > maxFileBytes:
		return 0, fmt.Errorf("%w: entry %q: %w", ErrBundle, h.Name, readlimit.ErrTooLarge)
	default:
		return n, nil
	}
}

// ModuleTree writes the tree of a module of a bundle Unpack wrote into
// unpacked: the files of its directories at its commit, as the directory
// dest, whole or not at all, as WriteTree does. A directory of the module
// the bundle does not have is none of it.
func ModuleTree(unpacked string, m rigger.SourcedModule, dest string) (err error) {
	if !commitPattern.MatchString(m.Commit) {
		return fmt.Errorf("%w: module %s %s: commit %q", ErrBundle, m.Source, m.Version, m.Commit)
	}

	src, err := os.OpenRoot(filepath.Join(unpacked, m.Commit))
	if errors.Is(err, fs.ErrNotExist) {
		return WriteTree(dest, nil)
	}

	if err != nil {
		return err
	}

	defer src.Close() //nolint:errcheck // read only

	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return err
	}

	tmp, err := os.MkdirTemp(filepath.Dir(dest), filepath.Base(dest)+".tmp-")
	if err != nil {
		return err
	}

	defer func() {
		if err != nil {
			_ = os.RemoveAll(tmp)
		}
	}()

	if err := copyDirs(src, tmp, m.Dirs); err != nil {
		return err
	}

	if err := os.Rename(tmp, dest); err != nil {
		if _, statErr := os.Stat(dest); statErr == nil {
			return os.RemoveAll(tmp)
		}

		return err
	}

	return nil
}

// copyDirs copies the regular files of the directories of src into dir,
// through an os.Root it closes before it returns.
func copyDirs(src *os.Root, dir string, dirs []string) (err error) {
	dst, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}

	defer func() {
		err = errors.Join(err, dst.Close())
	}()

	for _, d := range dirs {
		err := fs.WalkDir(src.FS(), path.Clean(d), func(p string, e fs.DirEntry, err error) error {
			switch {
			case errors.Is(err, fs.ErrNotExist) && p == path.Clean(d):
				return fs.SkipDir
			case err != nil:
				return err
			case e.IsDir() || !e.Type().IsRegular():
				return nil
			}

			return copyFile(src, dst, p)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// copyFile copies the file p of src to p of dst.
func copyFile(src, dst *os.Root, p string) error {
	in, err := src.Open(p)
	if err != nil {
		return err
	}
	defer in.Close() //nolint:errcheck // read only

	if err := dst.MkdirAll(path.Dir(p), 0o750); err != nil {
		return err
	}

	out, err := dst.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}

	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()

		return err
	}

	return out.Close()
}
