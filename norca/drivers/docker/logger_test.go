// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	docker "github.com/fsouza/go-dockerclient"
	"github.com/hashicorp/go-plugin"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/docker/docklog"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// A logger that takes the place of a lost one after a restart of the agent
// begins before the last output in the log files, so that nothing is missing.
func TestTakeOverFrom(t *testing.T) {
	ci.Parallel(t)

	cfg := &drivers.TaskConfig{Name: "web", AllocDir: t.TempDir()}
	start := time.Unix(0, 0)
	must.Eq(t, start, takeOverFrom(cfg)) // no log directory

	logDir := cfg.TaskDir().LogDir
	must.NoError(t, os.MkdirAll(logDir, 0o755))
	must.Eq(t, start, takeOverFrom(cfg))

	write := func(name, content string, modified time.Time) {
		path := filepath.Join(logDir, name)
		must.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		must.NoError(t, os.Chtimes(path, modified, modified))
	}
	last := time.Now().Add(-time.Hour).Truncate(time.Second)
	write("web.stdout.0", "", last.Add(3*time.Minute)) // made by the log collector
	must.Eq(t, start, takeOverFrom(cfg))

	write("web.stdout.1", "line\n", last.Add(-time.Minute))
	write("web.stderr.0", "line\n", last)
	write("other.stdout.0", "line\n", last.Add(time.Minute))
	must.Eq(t, last.Add(-docklog.Overlap), takeOverFrom(cfg))

	// a clock that went back
	write("web.stdout.1", "line\n", time.Now().Add(time.Hour))
	must.False(t, takeOverFrom(cfg).After(time.Now()))
}

// lastLinesLogger notes whether the end of the task was known at its stop.
type lastLinesLogger struct {
	docklog.DockerLogger
	h       *taskHandle
	stopped bool
	early   bool
}

func (l *lastLinesLogger) Stop() error {
	l.stopped = true
	l.early = l.h.ExitResult() == nil
	return nil
}

// The task ends for the agent after the rest of its output is collected: the
// log files are closed after the end.
func TestTaskHandle_EndWaitsForLogger(t *testing.T) {
	ci.Parallel(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/wait"):
			fmt.Fprint(w, `{"StatusCode":3}`)
		case strings.HasSuffix(r.URL.Path, "/stop"):
			w.WriteHeader(http.StatusNotModified)
		default:
			fmt.Fprint(w, `{"Id":"c1","State":{"Running":false}}`)
		}
	}))
	defer srv.Close()
	client, err := docker.NewClient(strings.Replace(srv.URL, "http://", "tcp://", 1))
	must.NoError(t, err)

	h := &taskHandle{
		dockerClient:        client,
		infinityClient:      client,
		logger:              testlog.HCLogger(t),
		task:                &drivers.TaskConfig{},
		containerID:         "c1",
		doneCh:              make(chan bool),
		waitCh:              make(chan struct{}),
		dloggerPluginClient: plugin.NewClient(&plugin.ClientConfig{HandshakeConfig: plugin.HandshakeConfig{MagicCookieKey: "x"}}),
	}
	logger := &lastLinesLogger{h: h}
	h.dlogger = logger
	h.run()

	<-h.waitCh
	must.True(t, logger.stopped)
	must.True(t, logger.early)
	must.Eq(t, 3, h.ExitResult().ExitCode)
}
