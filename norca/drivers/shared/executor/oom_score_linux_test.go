// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// procFixture gives a proc root and the pid of a process under it.
type procFixture func(t *testing.T) (procRoot string, pid int)

// fakePid is the process of a fake proc root.
const fakePid = 4242

// fakeProc is a temporary proc root with the process fakePid, whose
// oom_score_adj file holds adj.
func fakeProc(adj string) procFixture {
	return func(t *testing.T) (string, int) {
		root := t.TempDir()
		dir := filepath.Join(root, strconv.Itoa(fakePid))
		must.NoError(t, os.Mkdir(dir, 0o755))
		must.NoError(t, os.WriteFile(filepath.Join(dir, "oom_score_adj"), []byte(adj), 0o644))
		return root, fakePid
	}
}

// emptyProc is a temporary proc root without processes.
func emptyProc(t *testing.T) (string, int) {
	return t.TempDir(), fakePid
}

// startedTask is a real process that has the raised adjustment adj, the
// way a task inherits the adjustment of the agent that started it. Raising
// the adjustment needs no privilege.
func startedTask(adj int) procFixture {
	return func(t *testing.T) (string, int) {
		cmd := exec.Command("sleep", "60")
		must.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		file := filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "oom_score_adj")
		must.NoError(t, os.WriteFile(file, []byte(strconv.Itoa(adj)), 0))
		return "/proc", cmd.Process.Pid
	}
}

// oomScoreAdjOf reads the OOM score adjustment of pid under procRoot.
func oomScoreAdjOf(t *testing.T, procRoot string, pid int) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "oom_score_adj"))
	must.NoError(t, err)
	adj, err := strconv.Atoi(strings.TrimSpace(string(b)))
	must.NoError(t, err)
	return adj
}

func TestResetOOMScoreAdjAt(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		proc    procFixture
		wantErr error
	}{
		{name: "raised", proc: fakeProc("500\n")},
		{name: "lowered like an agent", proc: fakeProc("-1000\n")},
		{name: "already the default", proc: fakeProc("0\n")},
		{name: "no such process", proc: emptyProc, wantErr: fs.ErrNotExist},
		{name: "started task", proc: startedTask(500)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			root, pid := tc.proc(t)

			err := resetOOMScoreAdjAt(root, pid)
			if tc.wantErr != nil {
				must.ErrorIs(t, err, tc.wantErr)
				return
			}
			must.NoError(t, err)
			must.Eq(t, 0, oomScoreAdjOf(t, root, pid))
		})
	}
}
