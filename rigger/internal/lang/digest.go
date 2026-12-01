// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/rigger/module"
)

// Digest returns the tree digest of m (design 8.1): sha256 over one line
// per file, "<sha256 of the content>  <path>\n", sorted by path. The files
// are those of the module and of its local child modules, named from the
// directory of the module as in diagnostics (../lib/placement/outputs.hcl),
// so that the digest changes when a child changes. Hidden files and
// directories are left out, and nothing reads them (CheckPath); a name with
// a control character is an error. The result is "sha256:<hex>".
func Digest(m *Module) (string, error) {
	lines := map[string]string{}
	if err := digestFiles(m, "", lines); err != nil {
		return "", err
	}

	return treeDigest(lines), nil
}

// treeDigest is the digest of the lines of the files, sorted by path.
func treeDigest(lines map[string]string) string {
	names := make([]string, 0, len(lines))
	for name := range lines {
		names = append(names, name)
	}

	slices.Sort(names)

	h := sha256.New()
	for _, name := range names {
		_, _ = io.WriteString(h, lines[name]+"  "+name+"\n") // a hash takes every write
	}

	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// digestFiles adds the digests of the files of m and of its children, named
// with prefix.
func digestFiles(m *Module, prefix string, lines map[string]string) error {
	if m.FS == nil {
		return fmt.Errorf("the module %s has no files", m.Metadata.Name)
	}

	err := fs.WalkDir(m.FS, ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case p != "." && strings.HasPrefix(d.Name(), "."):
			if d.IsDir() {
				return fs.SkipDir
			}

			return nil
		case d.IsDir():
			return nil
		case !isRegular(d):
			return fmt.Errorf("%s: %w", path.Join(prefix, p), errNotRegular)
		}

		// A line is a hash and a name: the name is one line.
		name := path.Join(prefix, p)
		if err := checkName(name); err != nil {
			return err
		}

		sum, err := hashFile(m.FS, p)
		if err != nil {
			return err
		}

		lines[name] = sum

		return nil
	})
	if err != nil {
		return err
	}

	for _, c := range m.Children {
		if err := digestFiles(c.Module, path.Join(prefix, c.Source), lines); err != nil {
			return err
		}
	}

	return nil
}

// hashFile is the SHA-256 of the file p of fsys, in hex.
func hashFile(fsys fs.FS, p string) (string, error) {
	f, err := fsys.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close() //nolint:errcheck // read only

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// StackDigest returns the tree digest of a published stack (design 7.5):
// the digest of Digest over the files of the stack directory, its own
// modules, values, examples and lock file included, hidden files left out.
func StackDigest(s *Stack) (string, error) {
	lines := map[string]string{}
	if err := digestFiles(&Module{FS: s.FS, Metadata: module.Metadata{Name: s.Rigger.Name}}, "", lines); err != nil {
		return "", err
	}

	return treeDigest(lines), nil
}
