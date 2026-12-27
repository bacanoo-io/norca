// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// memFiles is a file system in memory. It counts its steps, the changes of
// files, and fails or ends at one of them; it knows what a power loss would
// leave. A rename over an open file and the removal of an open file are
// refused, as on Windows.
type memFiles struct {
	mu    sync.Mutex
	names map[string]*memFile
	// durable are the names that a power loss leaves.
	durable map[string]*memFile

	step   int
	failAt int  // this step fails (a write writes the half first)
	endAt  int  // this step and all after it fail: the process ended
	full   bool // no write succeeds
	open   int  // the open files

	failSync bool   // no Sync succeeds
	onSync   func() // called by a Sync, which writes what the file had before
}

type memFile struct {
	data   []byte
	synced []byte
	opens  int
}

var (
	errFail = errors.New("a step fails")
	errFull = errors.New("no space left on device")
)

func newMemFiles() *memFiles {
	return &memFiles{names: map[string]*memFile{}, durable: map[string]*memFile{}}
}

// next counts a step; m.mu is held.
func (m *memFiles) next() error {
	m.step++
	if m.step == m.failAt || m.ended() {
		return errFail
	}
	return nil
}

func (m *memFiles) ended() bool { return m.endAt > 0 && m.step >= m.endAt }

// after returns the files as they are after the end of the process.
func (m *memFiles) after() *memFiles {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := newMemFiles()
	for name, f := range m.names {
		c := &memFile{data: slices.Clone(f.data), synced: slices.Clone(f.data)}
		out.names[name], out.durable[name] = c, c
	}
	return out
}

// afterPowerLoss returns what a power loss surely leaves. With zeros it leaves
// the names and the lengths that were not synced as well, but zeros for the
// content.
func (m *memFiles) afterPowerLoss(zeros bool) *memFiles {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := m.durable
	if zeros {
		names = m.names
	}
	out := newMemFiles()
	for name, f := range names {
		data := slices.Clone(f.synced)
		if zeros && len(f.data) > len(data) {
			data = append(data, make([]byte, len(f.data)-len(data))...)
		}
		c := &memFile{data: data, synced: slices.Clone(data)}
		out.names[name], out.durable[name] = c, c
	}
	return out
}

func (m *memFiles) MkdirAll(string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.next()
}

func (m *memFiles) List(dir string) ([]fileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []fileInfo
	for _, name := range slices.Sorted(maps.Keys(m.names)) {
		if filepath.Dir(name) == filepath.Clean(dir) {
			out = append(out, fileInfo{name: filepath.Base(name), size: int64(len(m.names[name].data)), modified: time.Now()})
		}
	}
	return out, nil
}

func (m *memFiles) Open(path string) (file, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.names[path]
	if f == nil {
		return nil, fs.ErrNotExist
	}
	f.opens++
	m.open++
	return &memHandle{m: m, f: f}, nil
}

func (m *memFiles) OpenWrite(path string) (file, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.next(); err != nil {
		return nil, err
	}
	f := m.names[path]
	if f == nil {
		f = &memFile{}
		m.names[path] = f
	}
	f.opens++
	m.open++
	return &memHandle{m: m, f: f}, nil
}

// errOpen is no failure that a test asks for: it names a mistake.
func errOpen(what, path string) error { return fmt.Errorf("%s of the open file %s", what, path) }

func (m *memFiles) Rename(from, to string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.names[from].opens > 0 || m.names[to] != nil && m.names[to].opens > 0 {
		panic(errOpen("rename", from+" "+to))
	}
	if err := m.next(); err != nil {
		return err
	}
	m.names[to] = m.names[from]
	delete(m.names, from)
	return nil
}

func (m *memFiles) Remove(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.names[path]
	if f == nil {
		return nil
	}
	if f.opens > 0 {
		panic(errOpen("removal", path))
	}
	if err := m.next(); err != nil {
		return err
	}
	delete(m.names, path)
	delete(m.durable, path) // a removal may be on disk before the names made earlier
	return nil
}

func (m *memFiles) SyncDir(string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.next(); err != nil {
		return err
	}
	m.durable = maps.Clone(m.names)
	return nil
}

type memHandle struct {
	m      *memFiles
	f      *memFile
	closed bool
}

func (h *memHandle) ReadAt(p []byte, off int64) (int, error) {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if h.closed {
		panic("read of a closed file")
	}
	if off > int64(len(h.f.data)) {
		return 0, io.EOF
	}
	n := copy(p, h.f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (h *memHandle) WriteAt(p []byte, off int64) (int, error) {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	ended := h.m.ended()
	err := h.m.next()
	if h.m.full && err == nil {
		err = errFull
	}
	if ended {
		return 0, err
	}
	if err != nil {
		p = p[:len(p)/2]
	}
	if end := int(off) + len(p); end > len(h.f.data) {
		h.f.data = append(h.f.data, make([]byte, end-len(h.f.data))...)
	}
	copy(h.f.data[off:], p)
	return len(p), err
}

func (h *memHandle) Truncate(size int64) error {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if err := h.m.next(); err != nil {
		return err
	}
	h.f.data = append(h.f.data, make([]byte, max(int(size)-len(h.f.data), 0))...)[:size]
	return nil
}

func (h *memHandle) Size() (int64, error) {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	return int64(len(h.f.data)), nil
}

func (h *memHandle) Sync() error {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if err := h.m.next(); err != nil {
		return err
	}
	if h.m.failSync {
		return errFail
	}
	data := slices.Clone(h.f.data)
	if h.m.onSync != nil {
		h.m.mu.Unlock()
		h.m.onSync()
		h.m.mu.Lock()
	}
	h.f.synced = data
	return nil
}

func (h *memHandle) Close() error {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if h.closed {
		return fs.ErrClosed
	}
	h.closed = true
	h.f.opens--
	h.m.open--
	return nil
}

// namesOf returns the names of the files with the suffix in the directory.
func namesOf(t *testing.T, files fileSystem, dir, suffix string) []string {
	t.Helper()
	entries, err := files.List(dir)
	must.NoError(t, err)
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.name, suffix) {
			out = append(out, e.name)
		}
	}
	return out
}

func TestOSFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	var files osFiles
	must.NoError(t, files.MkdirAll(dir))
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, path := range []string{a, b} {
		f, err := files.OpenWrite(path)
		must.NoError(t, err)
		_, err = f.WriteAt([]byte(filepath.Base(path)+"123"), 0)
		must.NoError(t, err)
		must.NoError(t, f.Sync())
		must.NoError(t, f.Close())
	}
	must.NoError(t, files.Rename(a, b)) // replaces b
	must.NoError(t, files.SyncDir(dir))
	entries, err := files.List(dir)
	must.NoError(t, err)
	must.Len(t, 1, entries)
	must.Eq(t, "b", entries[0].name)
	must.Eq(t, 4, entries[0].size)

	f, err := files.OpenWrite(b) // keeps the content
	must.NoError(t, err)
	must.NoError(t, f.Truncate(2))
	size, err := f.Size()
	must.NoError(t, err)
	must.Eq(t, 2, size)
	got := make([]byte, 2)
	_, err = f.ReadAt(got, 0)
	must.NoError(t, err)
	must.Eq(t, "a1", string(got))
	must.NoError(t, f.Close())

	must.NoError(t, files.Remove(b))
	must.NoError(t, files.Remove(b)) // none is no error
	_, err = files.Open(b)
	must.ErrorIs(t, err, fs.ErrNotExist)
}
