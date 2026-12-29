// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package command

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

func interruptible(*exec.Cmd) {}

// interrupts are the ways in which a person or another program ends the command.
var interrupts = map[string]func(*exec.Cmd) error{
	"Ctrl-C":            func(cmd *exec.Cmd) error { return cmd.Process.Signal(os.Interrupt) },
	"SIGTERM":           func(cmd *exec.Cmd) error { return cmd.Process.Signal(syscall.SIGTERM) },
	"a closed terminal": func(cmd *exec.Cmd) error { return cmd.Process.Signal(syscall.SIGHUP) },
}

// A command that was started to outlive the terminal, or in the background of a script, goes on.
func TestOperatorBackupCopy_IgnoredSignals(t *testing.T) {
	b := newStoredBackup(t)
	dir := filepath.Join(t.TempDir(), "copy")
	p := b.start(t, "keyring.age", func(p *process) {
		p.Path, p.Args = "/bin/sh", append([]string{"sh", "-c", `trap "" INT HUP; exec "$@"`, "sh"}, p.Args...)
	}, "-copy-to", dir)
	must.NoError(t, p.Process.Signal(os.Interrupt))
	must.NoError(t, p.Process.Signal(syscall.SIGHUP))
	time.Sleep(200 * time.Millisecond) // an interrupt would end the download in this time
	p.goOn()
	out := p.end(t)
	must.Zero(t, p.ProcessState.ExitCode(), must.Sprint(out))
	must.Eq(t, b.saved.ID, lastLine(out))
}

// A program that reads the output, as head or a connection that breaks, ends the command with its
// next line. That is the one that comes when the whole state is decrypted.
func TestOperatorBackupRestoreBootstrap_ClosedOutput(t *testing.T) {
	b := newStoredBackup(t)
	r, w, err := os.Pipe()
	must.NoError(t, err)
	p := b.start(t, "keyring.age", func(p *process) { p.Stdout = w }, "-force")
	must.NoError(t, w.Close())
	must.NoError(t, r.Close())
	p.goOn()
	p.end(t)
	status := p.ProcessState.Sys().(syscall.WaitStatus)
	must.True(t, status.Signaled())
	must.Eq(t, syscall.SIGPIPE, status.Signal())
}
