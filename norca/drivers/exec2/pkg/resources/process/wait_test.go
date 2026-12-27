// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package process

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// newStatus makes the file for the exit status of a run, and returns its path and what writes it.
func newStatus(t *testing.T) (string, func(string)) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "web", "private", "status")
	must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	f, err := CreateStatus(path)
	must.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	return path, func(text string) {
		_, err := f.WriteString(text)
		must.NoError(t, err)
	}
}

func receive(t *testing.T, ch WaitCh) *drivers.ExitResult {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(10 * time.Second):
		t.Fatal("no result")
		return nil
	}
}

func TestWaitProc(t *testing.T) {
	for script, exp := range map[string]*drivers.ExitResult{
		"exit 0":     {},
		"exit 7":     {ExitCode: 7},
		"kill -9 $$": {ExitCode: 137, Signal: 9},
	} {
		cmd := exec.Command("sh", "-c", script)
		must.NoError(t, cmd.Start())
		must.Eq(t, exp, receive(t, WaitProc(cmd.Process)))
	}
}

// The process has ended before the client came back.
func TestWaitPID_Ended(t *testing.T) {
	cmd, p := startSleep(t, "0")
	_ = cmd.Wait()
	path, write := newStatus(t)
	_, err := WaitPID(p, path)
	must.ErrorIs(t, err, ErrGone)

	write("7")
	ch, err := WaitPID(p, path)
	must.NoError(t, err)
	must.Eq(t, &drivers.ExitResult{ExitCode: 7}, receive(t, ch))
}

// Another process that has the PID of the task now is not the task.
func TestWaitPID_OtherProcess(t *testing.T) {
	_, p := startSleep(t, "60")
	p.Started--
	path, write := newStatus(t)
	_, err := WaitPID(p, path)
	must.ErrorIs(t, err, ErrGone)
	write("0")
	ch, err := WaitPID(p, path)
	must.NoError(t, err)
	must.Eq(t, &drivers.ExitResult{}, receive(t, ch))
}

func TestWaitPID_Running(t *testing.T) {
	for text, exp := range map[string]int{"7": 7, "": drivers.ExitCodeUnknown} {
		cmd, p := startSleep(t, "0.5")
		path, write := newStatus(t)
		ch, err := WaitPID(p, path)
		must.NoError(t, err)
		select {
		case result := <-ch:
			t.Fatalf("a result of a process that runs: %v", result)
		case <-time.After(100 * time.Millisecond):
		}
		write(text)
		_ = cmd.Wait()
		result := receive(t, ch)
		must.Eq(t, exp, result.ExitCode)
		must.Eq(t, text == "", result.Err != nil)
	}
}

// A new run of the task has no status of the run before.
func TestCreateStatus(t *testing.T) {
	path, write := newStatus(t)
	write("7")
	code, err := readStatus(path)
	must.NoError(t, err)
	must.Eq(t, 7, code)

	f, err := CreateStatus(path)
	must.NoError(t, err)
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	must.NoError(t, err)
	must.Eq(t, 0o600, fi.Mode().Perm())
	_, err = readStatus(path)
	must.ErrorContains(t, err, "no exit status")

	write("8") // of the old run, which still ends
	_, err = readStatus(path)
	must.ErrorContains(t, err, "no exit status")
}

// Only the file that was made for the shim is one with a status.
func TestReadStatus_Planted(t *testing.T) {
	host := filepath.Join(t.TempDir(), "file")
	must.NoError(t, os.WriteFile(host, []byte("7"), 0o600))
	path, _ := newStatus(t)

	must.NoError(t, os.Remove(path))
	must.NoError(t, os.Symlink(host, path))
	_, err := readStatus(path)
	must.Error(t, err)

	must.NoError(t, os.Remove(path))
	must.NoError(t, os.WriteFile(path, []byte("7"), 0o600))
	must.NoError(t, os.Truncate(path, 1<<40))
	_, err = readStatus(path)
	must.ErrorContains(t, err, "too long")

	if os.Geteuid() == 0 {
		must.NoError(t, os.WriteFile(path, []byte("7"), 0o600))
		must.NoError(t, os.Chown(path, 80000, 80000))
		_, err = readStatus(path)
		must.ErrorContains(t, err, "belongs to the user 80000")
	}
}
