// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// A tree of git, or a layer, may name a file that the file system of this
// machine can't hold: on Windows a device name (aux, con.txt), a character
// it refuses (a:b, q?), a name that ends in a dot or a space, which Windows
// would write without them. Such a name is not written: the tree is written
// without it and records it (treeRecord), and a directory that holds one
// can't be read (skippedFS). So a module that has one fails and names it;
// the other modules of a repository are fetched.

// ErrNameNotHeld is the error of a file of a tree whose name this machine
// can't hold.
var ErrNameNotHeld = errors.New("the tree has a file of a name the file system of this machine can't hold " +
	"(Windows: a device name as aux or con.txt, a character as : ? * < > | \" \\, a name that ends in a dot or a space)")

// windowsDevices are the names Windows keeps for devices, with or without
// an extension.
var windowsDevices = []string{
	"con", "prn", "aux", "nul",
	"com0", "com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
	"lpt0", "lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9",
	"com¹", "com²", "com³", "lpt¹", "lpt²", "lpt³", "conin$", "conout$",
}

// holdable reports whether a file of a tree, its name slash separated, can
// be written under its name: anywhere but on Windows (windows) every name
// git takes can.
func holdable(name string, windows bool) bool {
	return !windows || firstNotHeld(name) < 0
}

// firstNotHeld returns the index of the first element of name that Windows
// can't hold, -1 for none.
func firstNotHeld(name string) int {
	for i, elem := range strings.Split(name, "/") {
		if !windowsHolds(elem) {
			return i
		}
	}

	return -1
}

// windowsHolds reports whether Windows holds a file or directory of the
// name elem.
func windowsHolds(elem string) bool {
	if elem == "" || strings.HasSuffix(elem, ".") || strings.HasSuffix(elem, " ") {
		return false
	}

	if strings.ContainsFunc(elem, func(r rune) bool { return r < 32 || strings.ContainsRune(`<>:"|?*\`, r) }) {
		return false
	}

	base, _, _ := strings.Cut(elem, ".")

	return !slices.Contains(windowsDevices, strings.ToLower(strings.TrimRight(base, " ")))
}

// notHeld is the part of name that is not written where names are those of
// Windows: name up to its first element Windows can't hold.
func notHeld(name string) string {
	elems := strings.Split(name, "/")

	return strings.Join(elems[:firstNotHeld(name)+1], "/")
}

// skippedNames collects the names of a tree that are not written.
type skippedNames struct {
	windows bool
	names   []string
}

// skip reports whether the file name is not written, and records it.
func (s *skippedNames) skip(name string) bool {
	if holdable(name, s.windows) {
		return false
	}

	if n := notHeld(name); !slices.Contains(s.names, n) {
		s.names = append(s.names, n)
	}

	return true
}

// sorted returns the names, sorted.
func (s *skippedNames) sorted() []string {
	slices.Sort(s.names)

	return s.names
}

// treeRecord is what the fetcher records of a tree it wrote into the cache,
// in the file recordPath of the tree.
type treeRecord struct {
	// Skipped are the names of the tree that were not written (notHeld),
	// slash separated, sorted.
	Skipped []string `json:"skipped,omitempty"`
	// Digest is the digest of the files of the tree as they were written
	// (treeDigest), compared on use.
	Digest string `json:"digest,omitempty"`
}

// recordPath is the file of the record of the tree in dir, beside it.
func recordPath(dir string) string {
	return filepath.Clean(dir) + ".json"
}

// writeRecord writes the record of the tree that will be in dir. It is
// written before the tree is renamed into place, so a tree is never there
// without its record; a record of another run of the same tree says the
// same.
func writeRecord(dir string, rec treeRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(dir), filepath.Base(dir)+".json.tmp-")
	if err != nil {
		return err
	}

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())

		return err
	}

	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())

		return err
	}

	if err := whileBusy(func() error { return renameReplace(tmp.Name(), recordPath(dir)) }); err != nil {
		_ = os.Remove(tmp.Name())

		return err
	}

	return nil
}

// readRecord reads the record of the tree in dir; none for a tree written
// before records were.
func readRecord(dir string) (treeRecord, error) {
	var rec treeRecord

	var data []byte

	err := whileBusy(func() error {
		var err error

		data, err = readShared(recordPath(dir))

		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return rec, nil
	}

	if err != nil {
		return rec, err
	}

	if err := json.Unmarshal(data, &rec); err != nil {
		return rec, fmt.Errorf("the record of the tree %s: %w", dir, err)
	}

	return rec, nil
}

// readShared reads the file name, opened with openShared, so that a
// rename over the record by another fetch is not refused while it is read.
func readShared(name string) ([]byte, error) {
	f, err := openShared(name)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	return io.ReadAll(f)
}

// TreeFS returns the files of a tree of the cache in dir, as Checkout
// returns it: a directory that holds a name the tree has and this machine
// can't hold can't be read (ErrNameNotHeld).
func TreeFS(dir string) fs.FS {
	rec, err := readRecord(dir)
	if err != nil {
		return errFS{err: err}
	}

	return treeFS(dir, rec)
}

// treeFS returns the files of the tree in dir with its record.
func treeFS(dir string, rec treeRecord) fs.FS {
	return withSkipped(os.DirFS(dir), rec.Skipped)
}

// withSkipped returns the files of a tree written without the names
// skipped (treeRecord.Skipped).
func withSkipped(fsys fs.FS, skipped []string) fs.FS {
	if len(skipped) == 0 {
		return fsys
	}

	s := skippedFS{FS: fsys, names: map[string]bool{}, dirs: map[string]string{}}

	for _, name := range skipped {
		s.names[name] = true
		if _, ok := s.dirs[path.Dir(name)]; !ok {
			s.dirs[path.Dir(name)] = name
		}
	}

	return s
}

// skippedFS is the files of a tree that has names it was written without.
type skippedFS struct {
	fs.FS

	names map[string]bool
	// dirs are the directories that hold a name skipped, and the first.
	dirs map[string]string
}

// check returns the error of a name that is skipped, or of a directory
// that holds one.
func (s skippedFS) check(op, name string) error {
	if s.names[name] {
		return &fs.PathError{Op: op, Path: name, Err: ErrNameNotHeld}
	}

	if first, ok := s.dirs[name]; ok {
		return &fs.PathError{Op: op, Path: first, Err: ErrNameNotHeld}
	}

	return nil
}

// Open opens a file; a directory that holds a name skipped can't be opened.
func (s skippedFS) Open(name string) (fs.File, error) {
	if err := s.check(opOpen, name); err != nil {
		return nil, err
	}

	return s.FS.Open(name)
}

// ReadDir reads a directory that holds no name skipped.
func (s skippedFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := s.check("readdir", name); err != nil {
		return nil, err
	}

	return fs.ReadDir(s.FS, name)
}

// Stat is fs.Stat of a name that is not skipped.
func (s skippedFS) Stat(name string) (fs.FileInfo, error) {
	if err := s.check("stat", name); err != nil {
		return nil, err
	}

	return fs.Stat(s.FS, name)
}

// ReadFile is fs.ReadFile of a name that is not skipped.
func (s skippedFS) ReadFile(name string) ([]byte, error) {
	if err := s.check("read", name); err != nil {
		return nil, err
	}

	return fs.ReadFile(s.FS, name)
}

// errFS is a tree whose record can't be read: nothing of it is.
type errFS struct{ err error }

// Open fails.
func (e errFS) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: opOpen, Path: name, Err: e.err}
}
