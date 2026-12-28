// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package docklog

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/base"
)

// A docker logger lives on when the client that started it ends, and from then on nobody
// reads what it logs. Its next line there does not end it. The test binary serves as the
// logger (see z_docker_logger_cmd.go), and its first write is the handshake of the plugin.
func TestDockerLoggerCmd_BrokenPipe(t *testing.T) {
	ci.Parallel(t)

	r, w, err := os.Pipe()
	must.NoError(t, err)
	must.NoError(t, r.Close()) // no reader

	bin, err := os.Executable()
	must.NoError(t, err)
	cmd := exec.Command(bin, PluginName, "test")
	cmd.Env = append(os.Environ(), base.Handshake.MagicCookieKey+"="+base.Handshake.MagicCookieValue)
	cmd.Stdout, cmd.Stderr = w, w
	must.NoError(t, cmd.Start())
	must.NoError(t, w.Close())

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	select {
	case err := <-exited:
		t.Fatalf("the docker logger ended: %v", err)
	case <-time.After(2 * time.Second):
	}
}

// brokenOnce is a pipe to the log collector whose first write finds no reader.
type brokenOnce struct {
	memoryLog
	broken atomic.Bool
}

func (b *brokenOnce) Write(p []byte) (int, error) {
	if b.broken.CompareAndSwap(false, true) {
		return 0, errors.New("broken pipe")
	}
	return b.memoryLog.Write(p)
}

// For a moment nobody reads the pipe, as when another process begins to collect. The
// container goes on writing, so the answer of the daemon has no end: the logger must leave
// it, and ask again for what it could not hand over. The daemon is on a Unix socket, as
// Docker is.
func TestDockerLogger_GoesOnAfterAFailedWrite(t *testing.T) {
	ci.Parallel(t)

	socket := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := net.Listen("unix", socket)
	must.NoError(t, err)
	stop := make(chan struct{})
	srv := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/logs") {
				containerState(true)(w, r)
				return
			}
			for i := 0; ; i++ {
				sendOutput(w, fmt.Sprintf("line %d\n", i))
				select {
				case <-r.Context().Done():
					return
				case <-stop:
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		})}}
	srv.Start()

	out := &brokenOnce{}
	d := NewDockerLogger(testlog.HCLogger(t)).(*dockerLogger)
	d.stdout, d.stderr = out, &memoryLog{}
	must.NoError(t, d.Start(&StartOpts{Endpoint: "unix://" + socket, ContainerID: "c1"}))
	t.Cleanup(func() {
		close(stop)
		d.cancelCtx()
		<-d.doneCh
		srv.Close()
	})

	waitForOutput(t, &out.memoryLog, "line 0\nline 1\nline 2\n")
}
