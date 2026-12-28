// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package logmon

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/shoenig/test/must"
)

// A logmon lives on when the client that started it ends, and from then on nobody reads
// what it logs. Its next line there, which it writes when the output of the task begins
// anew, does not end it. The test binary serves as the logmon (see z_logmon_cmd.go), and
// its first write is the handshake of the plugin.
func TestLogmonCmd_BrokenPipe(t *testing.T) {
	ci.Parallel(t)

	r, w, err := os.Pipe()
	must.NoError(t, err)
	must.NoError(t, r.Close()) // no reader

	bin, err := os.Executable()
	must.NoError(t, err)
	cmd := exec.Command(bin, "logmon", "test")
	cmd.Env = append(os.Environ(), base.Handshake.MagicCookieKey+"="+base.Handshake.MagicCookieValue)
	cmd.Stdout, cmd.Stderr = w, w
	must.NoError(t, cmd.Start())
	must.NoError(t, w.Close())

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	select {
	case err := <-exited:
		t.Fatalf("logmon ended: %v", err)
	case <-time.After(2 * time.Second):
	}
}
