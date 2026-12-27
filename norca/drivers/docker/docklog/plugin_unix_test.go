// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package docklog

import (
	"net"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/hashicorp/go-plugin"
	"github.com/shoenig/test/must"
)

// A logger that runs but cannot be used is ended: another one takes its place, and both
// would write into the log files.
func TestReattachDockerLogger_EndsUnusable(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	must.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })

	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "plugin.sock"))
	must.NoError(t, err)
	defer listener.Close()

	_, _, err = ReattachDockerLogger(&plugin.ReattachConfig{
		Protocol: "unknown", Addr: listener.Addr(), Pid: cmd.Process.Pid,
	})
	must.Error(t, err)
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the logger still runs")
	}
}
