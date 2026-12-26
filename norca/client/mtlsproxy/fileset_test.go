// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mtlsproxy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// testPair is version v of a key and its certificate, in the order the mtls
// hook writes them.
func testPair(v int) []File {
	return []File{
		{Name: "key.pem", Contents: fmt.Appendf(nil, "key-%d", v)},
		{Name: "cert.pem", Contents: fmt.Appendf(nil, "cert-%d", v)},
	}
}

// readTestPair reads the key and the certificate through their paths in dir,
// as Envoy does, and returns the versions they belong to.
func readTestPair(t *testing.T, dir string) (key, cert string) {
	t.Helper()
	k, err := os.ReadFile(filepath.Join(dir, "key.pem"))
	must.NoError(t, err)
	c, err := os.ReadFile(filepath.Join(dir, "cert.pem"))
	must.NoError(t, err)
	return strings.TrimPrefix(string(k), "key-"), strings.TrimPrefix(string(c), "cert-")
}

// setEntries returns the names of dir that start with "..".
func setEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "..") {
			out = append(out, e.Name())
		}
	}
	return out
}

// checkLayout checks that the files of the set cert in dir are links into
// ..cert, which links to a version directory holding them, and returns that
// directory.
func checkLayout(t *testing.T, dir string) string {
	t.Helper()
	for _, name := range []string{"key.pem", "cert.pem"} {
		target, err := os.Readlink(filepath.Join(dir, name))
		must.NoError(t, err)
		must.Eq(t, filepath.Join("..cert", name), target)
	}
	version, err := os.Readlink(filepath.Join(dir, "..cert"))
	must.NoError(t, err)
	must.StrHasPrefix(t, "..cert-", version)
	must.False(t, filepath.IsAbs(version), must.Sprint("the links must be relative, for a task that mounts the directory elsewhere"))
	info, err := os.Lstat(filepath.Join(dir, version))
	must.NoError(t, err)
	must.True(t, info.IsDir())
	return version
}

func skipWithoutLinks(t *testing.T) {
	t.Helper()
	if !fileSetLinks {
		t.Skip("file sets are written without symlinks on this OS")
	}
}

// TestFileSetWriter_Write checks the layout after the first write and after
// replacements: the files are links into the stable link, which moves to
// the new version; the previous version stays until the next replacement.
func TestFileSetWriter_Write(t *testing.T) {
	ci.Parallel(t)
	skipWithoutLinks(t)

	dir := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(dir, "bundle.pem"), []byte("bundle"), 0o600))
	w := &FileSetWriter{Dir: dir}

	must.NoError(t, w.Write("cert", "", testPair(1)))
	first := checkLayout(t, dir)
	must.SliceContainsAll(t, []string{"..cert", first}, setEntries(t, dir))
	key, cert := readTestPair(t, dir)
	must.Eq(t, "1", key)
	must.Eq(t, "1", cert)

	must.NoError(t, w.Write("cert", "", testPair(2)))
	second := checkLayout(t, dir)
	must.NotEq(t, first, second)
	must.SliceContainsAll(t, []string{"..cert", first, second}, setEntries(t, dir))
	key, cert = readTestPair(t, dir)
	must.Eq(t, "2", key)
	must.Eq(t, "2", cert)

	// The version before the previous one is removed.
	must.NoError(t, w.Write("cert", "", testPair(3)))
	third := checkLayout(t, dir)
	must.SliceContainsAll(t, []string{"..cert", second, third}, setEntries(t, dir))
	key, cert = readTestPair(t, dir)
	must.Eq(t, "3", key)
	must.Eq(t, "3", cert)

	// Another set of the directory and the single files are left alone.
	must.NoError(t, w.Write("link", "", []File{{Name: "link-key.pem", Contents: []byte("k")}}))
	must.NoError(t, w.Write("cert", "", testPair(4)))
	b, err := os.ReadFile(filepath.Join(dir, "link-key.pem"))
	must.NoError(t, err)
	must.Eq(t, "k", string(b))
	b, err = os.ReadFile(filepath.Join(dir, "bundle.pem"))
	must.NoError(t, err)
	must.Eq(t, "bundle", string(b))
}

// TestFileSetWriter_Write_OneMove checks what a reader that reloads on every
// move into the directory sees: after each move the key and the certificate
// are of the same version, the first write included, and a replacement is
// exactly one move, the stable link.
func TestFileSetWriter_Write_OneMove(t *testing.T) {
	ci.Parallel(t)
	skipWithoutLinks(t)

	dir := t.TempDir()
	var moves []string
	w := &FileSetWriter{Dir: dir}
	w.moved = func(name string) {
		moves = append(moves, name)
		if !slices.Contains(moves, "cert.pem") {
			// the first write, before the certificate exists
			return
		}
		key, cert := readTestPair(t, dir)
		must.Eq(t, key, cert, must.Sprintf("a reload after the move of %s reads a mismatched pair", name))
	}

	must.NoError(t, w.Write("cert", "", testPair(1)))
	must.Eq(t, []string{"..cert", "key.pem", "cert.pem"}, moves)

	for v := 2; v <= 4; v++ {
		moves = nil
		must.NoError(t, w.Write("cert", "", testPair(v)))
		must.Eq(t, []string{"..cert"}, moves)
		key, cert := readTestPair(t, dir)
		must.Eq(t, fmt.Sprint(v), key)
		must.Eq(t, fmt.Sprint(v), cert)
	}
}

// TestFileSetWriter_Write_OldWriter shows the defect the sets fix: written
// one by one, as before and where symlinks are not available, a reader that
// reloads after the move of the key reads the new key with the old
// certificate.
func TestFileSetWriter_Write_OldWriter(t *testing.T) {
	ci.Parallel(t)

	dir := t.TempDir()
	w := &FileSetWriter{Dir: dir}
	w.direct.Store(true)
	must.NoError(t, w.Write("cert", "", testPair(1)))

	var seen [][2]string
	w.moved = func(string) {
		key, cert := readTestPair(t, dir)
		seen = append(seen, [2]string{key, cert})
	}
	must.NoError(t, w.Write("cert", "", testPair(2)))
	must.Eq(t, [][2]string{{"2", "1"}, {"2", "2"}}, seen)
	must.SliceEmpty(t, setEntries(t, dir))
}

// TestFileSetWriter_Write_Upgrade checks that regular files of an older
// client become the layout without a move that mismatches the pair: the
// current files become links to a version with their contents first.
func TestFileSetWriter_Write_Upgrade(t *testing.T) {
	ci.Parallel(t)
	skipWithoutLinks(t)

	dir := t.TempDir()
	for _, f := range testPair(1) {
		must.NoError(t, os.WriteFile(filepath.Join(dir, f.Name), f.Contents, 0o600))
	}
	var moves []string
	w := &FileSetWriter{Dir: dir}
	w.moved = func(name string) {
		moves = append(moves, name)
		key, cert := readTestPair(t, dir)
		must.Eq(t, key, cert, must.Sprintf("a reload after the move of %s reads a mismatched pair", name))
	}

	must.NoError(t, w.Write("cert", "", testPair(2)))
	must.Eq(t, []string{"..cert", "key.pem", "cert.pem", "..cert"}, moves)
	current := checkLayout(t, dir)
	key, cert := readTestPair(t, dir)
	must.Eq(t, "2", key)
	must.Eq(t, "2", cert)
	// The version of the old files is the previous one.
	must.Len(t, 3, setEntries(t, dir))
	for _, e := range setEntries(t, dir) {
		if e == "..cert" || e == current {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e, "cert.pem"))
		must.NoError(t, err)
		must.Eq(t, "cert-1", string(b))
	}

	// A set with one file missing has no current pair to keep.
	partial := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(partial, "cert.pem"), []byte("cert-1"), 0o600))
	w = &FileSetWriter{Dir: partial}
	must.NoError(t, w.Write("cert", "", testPair(2)))
	checkLayout(t, partial)
	must.Len(t, 2, setEntries(t, partial))
	key, cert = readTestPair(t, partial)
	must.Eq(t, "2", key)
	must.Eq(t, "2", cert)
}

// TestFileSetWriter_Write_SymlinkFails checks the fallback when a symlink
// can't be created: the files are written one by one, the key first, and
// the writer doesn't try symlinks again.
func TestFileSetWriter_Write_SymlinkFails(t *testing.T) {
	ci.Parallel(t)

	dir := t.TempDir()
	calls := 0
	var moves []string
	w := &FileSetWriter{
		Dir: dir,
		symlink: func(string, string) error {
			calls++
			return errors.New("operation not permitted")
		},
		moved: func(name string) { moves = append(moves, name) },
	}
	for v := 1; v <= 2; v++ {
		must.NoError(t, w.Write("cert", "", testPair(v)))
		key, cert := readTestPair(t, dir)
		must.Eq(t, fmt.Sprint(v), key)
		must.Eq(t, fmt.Sprint(v), cert)
	}
	must.Eq(t, []string{"key.pem", "cert.pem", "key.pem", "cert.pem"}, moves)
	if fileSetLinks {
		must.Eq(t, 1, calls)
	} else {
		must.Eq(t, 0, calls)
	}
	must.SliceEmpty(t, setEntries(t, dir), must.Sprint("the failed attempt left files behind"))
	for _, name := range []string{"key.pem", "cert.pem"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		must.NoError(t, err)
		must.True(t, info.Mode().IsRegular())
	}
}

// TestFileSetWriter_Remove checks that removing a set removes its files, its
// stable link, its versions and stale temporary links, and nothing else.
func TestFileSetWriter_Remove(t *testing.T) {
	ci.Parallel(t)

	dir := t.TempDir()
	w := &FileSetWriter{Dir: dir}
	must.NoError(t, w.Write("cert", "", testPair(1)))
	must.NoError(t, w.Write("cert", "", testPair(2)))
	must.NoError(t, w.Write("link", "", []File{{Name: "link-key.pem", Contents: []byte("k")}}))
	must.NoError(t, os.WriteFile(filepath.Join(dir, "bundle.pem"), []byte("bundle"), 0o600))
	if fileSetLinks {
		// a temporary link a crash left behind
		must.NoError(t, os.Symlink("..cert-1", filepath.Join(dir, "..cert.tmp-1")))
	}

	must.NoError(t, w.Remove("cert", "key.pem", "cert.pem"))
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	var names []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "..link") {
			names = append(names, e.Name())
		}
	}
	must.Eq(t, []string{"bundle.pem", "link-key.pem"}, names)

	// Removing what is gone is no error.
	must.NoError(t, w.Remove("cert", "key.pem", "cert.pem"))
}

// TestReadFileSet checks that the files of a set are read from one version,
// also when the stable link moves after the first read, and that single
// files are read from the directory.
func TestReadFileSet(t *testing.T) {
	ci.Parallel(t)

	dir := t.TempDir()
	w := &FileSetWriter{Dir: dir}
	must.NoError(t, w.Write("cert", "", testPair(1)))
	got, err := ReadFileSet("", dir, "cert.pem", "key.pem")
	must.NoError(t, err)
	must.Eq(t, []string{"cert-1", "key-1"}, []string{string(got[0]), string(got[1])})

	if fileSetLinks {
		// The first file resolves to version 1, then version 2 is swapped
		// in: the key still comes from version 1.
		first, err := filepath.EvalSymlinks(filepath.Join(dir, "cert.pem"))
		must.NoError(t, err)
		must.NoError(t, w.Write("cert", "", testPair(2)))
		b, err := os.ReadFile(filepath.Join(filepath.Dir(first), "key.pem"))
		must.NoError(t, err)
		must.Eq(t, "key-1", string(b))
		got, err = ReadFileSet("", dir, "cert.pem", "key.pem")
		must.NoError(t, err)
		must.Eq(t, []string{"cert-2", "key-2"}, []string{string(got[0]), string(got[1])})
	}

	plain := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(plain, "cert.pem"), []byte("c"), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(plain, "key.pem"), []byte("k"), 0o600))
	got, err = ReadFileSet("", plain, "cert.pem", "key.pem")
	must.NoError(t, err)
	must.Eq(t, []string{"c", "k"}, []string{string(got[0]), string(got[1])})

	_, err = ReadFileSet("", t.TempDir(), "cert.pem", "key.pem")
	must.ErrorIs(t, err, os.ErrNotExist)
}

// The task can write the directory. The writer writes to nothing that a link of
// the task leads to, and only the links of a set are read.
func TestFileSetWriter_PlantedLinks(t *testing.T) {
	ci.Parallel(t)
	if !fileSetLinks {
		t.Skip("no symbolic links here")
	}
	for _, direct := range []bool{false, true} {
		t.Run(fmt.Sprintf("direct=%v", direct), func(t *testing.T) {
			top := t.TempDir()
			alloc, host := filepath.Join(top, "id"), filepath.Join(top, "host")
			dir := filepath.Join(alloc, "web", "secrets", "mtls")
			must.NoError(t, os.MkdirAll(dir, 0o755))
			must.NoError(t, os.MkdirAll(host, 0o700))
			for _, name := range []string{"cert.pem", "key.pem"} {
				must.NoError(t, os.WriteFile(filepath.Join(host, name), []byte("host"), 0o600))
			}
			unchanged := func() {
				t.Helper()
				entries, err := os.ReadDir(host)
				must.NoError(t, err)
				must.Len(t, 2, entries)
				for _, e := range entries {
					b, err := os.ReadFile(filepath.Join(host, e.Name()))
					must.NoError(t, err)
					must.Eq(t, "host", string(b))
				}
			}
			w := &FileSetWriter{Dir: dir, AllocDir: alloc}
			w.direct.Store(direct)
			must.NoError(t, os.Symlink(filepath.Join(host, "cert.pem"), filepath.Join(dir, "cert.pem")))
			must.NoError(t, os.Symlink(filepath.Join(host, "key.pem"), filepath.Join(dir, "key.pem")))
			_, err := ReadFileSet(alloc, dir, "cert.pem", "key.pem")
			must.Error(t, err)
			must.NoError(t, w.Write("cert", "", testPair(1)))
			got, err := ReadFileSet(alloc, dir, "cert.pem", "key.pem")
			must.NoError(t, err)
			must.Eq(t, []string{"cert-1", "key-1"}, []string{string(got[0]), string(got[1])})
			unchanged()

			// the link of the set, or its version, leads to the host
			for _, name := range []string{"..cert", "..cert-1"} {
				must.NoError(t, os.RemoveAll(filepath.Join(dir, "..cert")))
				must.NoError(t, os.RemoveAll(filepath.Join(dir, "cert.pem")))
				must.NoError(t, os.Symlink("../../../../host", filepath.Join(dir, name)))
				if name != "..cert" {
					must.NoError(t, os.Symlink(name, filepath.Join(dir, "..cert")))
				}
				must.NoError(t, os.Symlink("..cert/cert.pem", filepath.Join(dir, "cert.pem")))
				_, err = ReadFileSet(alloc, dir, "cert.pem", "key.pem")
				must.Error(t, err)
				must.NoError(t, w.Write("cert", "", testPair(2)))
				unchanged()
				must.NoError(t, w.Remove("cert", "cert.pem", "key.pem"))
				unchanged()
			}

			// the directory itself
			must.NoError(t, os.RemoveAll(dir))
			must.NoError(t, os.Symlink(host, dir))
			must.Error(t, w.Write("cert", "", testPair(3)))
			must.Error(t, w.WriteFile("cert.pem", "", []byte("x")))
			must.Error(t, w.Remove("cert", "cert.pem"))
			_, err = ReadFileSet(alloc, dir, "cert.pem", "key.pem")
			must.Error(t, err)
			files := &Writer{Dir: dir, AllocDir: alloc, PruneEndpoints: true}
			_, err = files.Write(map[string][]byte{BootstrapFile: []byte("{}")})
			must.Error(t, err)
			unchanged()
		})
	}
}
