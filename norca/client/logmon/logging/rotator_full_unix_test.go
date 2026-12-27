// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package logging

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// syncBuffer collects what the rotator logs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) lines(text string) (found []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for line := range strings.Lines(b.buf.String()) {
		if strings.Contains(line, text) {
			found = append(found, line)
		}
	}
	return found
}

// breakFile makes the next write to the current file fail, and the directory one in which the
// rotator opens no file. The returned function makes it usable again.
func breakFile(t *testing.T, fr *FileRotator, logs string) (repair func()) {
	t.Helper()
	readOnly, err := os.Open(filepath.Join(logs, fr.fileName(0)))
	must.NoError(t, err)
	must.NoError(t, os.Rename(logs, logs+".moved"))
	must.NoError(t, os.Symlink(logs+".moved", logs))
	fr.lock.Lock()
	defer fr.lock.Unlock()
	must.NoError(t, fr.currentFile.Close())
	fr.currentFile = readOnly
	return func() {
		must.NoError(t, os.Remove(logs))
		must.NoError(t, os.Rename(logs+".moved", logs))
	}
}

func waitContent(t *testing.T, path, want string) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		raw, err := os.ReadFile(path)
		if err == nil && string(raw) != want {
			err = fmt.Errorf("the file has %d bytes, want %d", len(raw), len(want))
		}
		return err
	}), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
}

// A file that cannot be written for a time: what fits into the buffer is written later, the
// rest is dropped and counted, and the rotator goes on by itself.
func TestFileRotator_WriteFails(t *testing.T) {
	ci.Parallel(t)
	_, logs := linkDirs(t)
	var out syncBuffer
	fr, err := NewFileRotator(logs, "web.stdout", 10, 10<<20, hclog.New(&hclog.LoggerOptions{Output: &out}))
	must.NoError(t, err)
	defer fr.Close()

	repair := breakFile(t, fr, logs)
	line := strings.Repeat("x", 1023) + "\n"
	kept, lost := 0, 0
	for range 200 {
		if _, err := fr.Write([]byte(line)); err != nil {
			lost += len(line)
		} else {
			kept++
		}
	}
	must.Eq(t, logBufferSize/len(line), kept)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(out.lines("cannot write")) == 1 }),
		wait.Timeout(5*time.Second), wait.Gap(10*time.Millisecond)))
	time.Sleep(5 * bufferFlushDuration)
	must.Len(t, 1, out.lines("cannot write"), must.Sprint("once per period"))

	repair()
	waitContent(t, filepath.Join(logs, "web.stdout.0"), strings.Repeat(line, kept))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		again := out.lines("written again")
		return len(again) == 1 && strings.Contains(again[0], fmt.Sprintf("missing_bytes=%d", lost))
	}), wait.Timeout(5*time.Second), wait.Gap(10*time.Millisecond)))
	_, err = fr.Write([]byte("and on\n"))
	must.NoError(t, err)
	waitContent(t, filepath.Join(logs, "web.stdout.0"), strings.Repeat(line, kept)+"and on\n")
}

// What is still in the buffer at the end counts as missing too.
func TestFileRotator_WriteFailsUntilClose(t *testing.T) {
	ci.Parallel(t)
	_, logs := linkDirs(t)
	var out syncBuffer
	fr, err := NewFileRotator(logs, "web.stdout", 10, 10<<20, hclog.New(&hclog.LoggerOptions{Output: &out}))
	must.NoError(t, err)
	breakFile(t, fr, logs)
	_, err = fr.Write([]byte("the last words\n"))
	must.NoError(t, err)
	must.NoError(t, fr.Close())
	must.Len(t, 1, out.lines("missing_bytes=15"))
}

// The next file cannot be opened: the current one stays in use, and the change of the file is
// tried again.
func TestFileRotator_RotationFails(t *testing.T) {
	ci.Parallel(t)
	host, logs := linkDirs(t)
	fr, err := NewFileRotator(logs, "web.stdout", 10, 10, testlog.HCLogger(t))
	must.NoError(t, err)
	defer fr.Close()
	_, err = fr.Write([]byte("123456789\n"))
	must.NoError(t, err)

	must.NoError(t, os.Rename(logs, logs+".moved"))
	must.NoError(t, os.Symlink(host, logs))
	_, err = fr.Write([]byte("dropped\n"))
	must.Error(t, err)
	assertHostUnchanged(t, host)

	must.NoError(t, os.Remove(logs))
	must.NoError(t, os.Rename(logs+".moved", logs))
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		_, err := fr.Write([]byte("again\n"))
		return err
	}), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))
	waitContent(t, filepath.Join(logs, "web.stdout.0"), "123456789\n")
	waitContent(t, filepath.Join(logs, "web.stdout.1"), "again\n")
}

// Close may come while the task still writes. It leaves no file open, and a later write
// is refused.
func TestFileRotator_CloseWhileWriting(t *testing.T) {
	ci.Parallel(t)
	for range 20 {
		_, logs := linkDirs(t)
		fr, err := NewFileRotator(logs, "web.stdout", 2, 1<<16, hclog.NewNullLogger())
		must.NoError(t, err)
		ended := make(chan error, 1)
		go func() {
			for {
				if _, err := fr.Write([]byte(strings.Repeat("z", 1023) + "\n")); err != nil {
					ended <- err
					return
				}
			}
		}()
		time.Sleep(10 * time.Millisecond)
		must.NoError(t, fr.Close())
		select {
		case err := <-ended:
			must.ErrorIs(t, err, ErrClosed)
		case <-time.After(5 * time.Second):
			t.Fatal("the closed rotator takes writes")
		}
		must.ErrorIs(t, fr.currentFile.Close(), os.ErrClosed)
	}
}

// Files that the task put beside its logs are neither counted, nor removed, nor named in
// the log of the agent.
func TestFileRotator_ForeignNames(t *testing.T) {
	ci.Parallel(t)
	_, logs := linkDirs(t)
	foreign := []string{"web.stdout.x", "web.stdoutx", "web.stdout", "web.stdout.+7", "web.stdout.07", "web.stdout.-1"}
	for _, name := range foreign {
		must.NoError(t, os.WriteFile(filepath.Join(logs, name), nil, 0o644))
	}
	var out syncBuffer
	fr, err := NewFileRotator(logs, "web.stdout", 2, 10, hclog.New(&hclog.LoggerOptions{Output: &out}))
	must.NoError(t, err)
	defer fr.Close()
	for range 5 {
		_, err := fr.Write([]byte("123456789\n"))
		must.NoError(t, err)
	}
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		_, err := os.Stat(filepath.Join(logs, "web.stdout.2"))
		return errors.Is(err, os.ErrNotExist)
	}), wait.Timeout(5*time.Second), wait.Gap(10*time.Millisecond)))
	must.NoError(t, fr.Close())
	for _, name := range append(foreign, "web.stdout.3", "web.stdout.4") {
		_, err := os.Stat(filepath.Join(logs, name))
		must.NoError(t, err)
	}
	must.SliceEmpty(t, out.lines("web.stdout"))
	must.SliceEmpty(t, out.lines("index"))
}
