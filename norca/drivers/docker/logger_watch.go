// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"errors"
	"io"
	"time"

	plugin "github.com/hashicorp/go-plugin"

	"github.com/bacanoo-io/norca/norca/client/lib/fifo"
	"github.com/bacanoo-io/norca/norca/drivers/docker/docklog"
	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils"
	"github.com/hashicorp/go-hclog"
)

// The output of a container comes to the log files through a process of its own, the
// docker logger. While the container runs, the driver watches this process, and starts
// another one in its place when it ends. Docker keeps the output, so nothing is lost: the
// new one begins a little before the last output that is in the log files.
//
// The driver keeps the pipes to the log files open meanwhile, as their reader is done when
// no writer is left. On Windows it cannot: there it only tells that the output is lost.

const (
	// loggerRestartWait is the pause before the second new docker logger in a row. Each
	// further one doubles it, up to loggerRestartMaxWait.
	loggerRestartWait    = time.Second
	loggerRestartMaxWait = time.Minute

	// loggerSteady is how long a docker logger runs until the next end counts as the
	// first one.
	loggerSteady = 10 * time.Minute
)

// startLogger starts a docker logger that collects the output since the time.
type startLogger func(since time.Time) (docklog.DockerLogger, *plugin.Client, error)

// loggerWatch is the watch over the docker logger of a running container.
type loggerWatch struct {
	handle *taskHandle
	start  startLogger
	emit   func(message string) // tells the task what happened

	pipes      []io.Closer // held open until release
	canRestart bool
	cancel     context.CancelFunc
	done       chan struct{}
}

// watchLogger begins the watch over the docker logger of the handle, before run.
func (h *taskHandle) watchLogger(ctx context.Context, start startLogger, emit func(message string)) {
	w := &loggerWatch{handle: h, start: start, emit: emit, canRestart: true, done: make(chan struct{})}
	for _, path := range []string{h.task.StdoutPath, h.task.StderrPath} {
		pipe, err := fifo.HoldWriter(path)
		switch {
		case errors.Is(err, errors.ErrUnsupported):
			w.canRestart = false
		case err != nil:
			h.logger.Warn("failed to hold a pipe of the logs open", "path", path, "error", err)
		default:
			w.pipes = append(w.pipes, pipe)
		}
	}
	ctx, w.cancel = context.WithCancel(ctx)
	h.loggerWatch = w
	go func() {
		defer close(w.done)
		w.run(ctx)
	}()
}

// end ends the watch when the container has ended. Docker may still have output that
// nobody collected: without a docker logger it starts a last one, for the caller to stop.
func (w *loggerWatch) end() {
	w.cancel()
	<-w.done
	if w.canRestart && w.handle.dloggerPluginClient.Exited() {
		if err := w.replace(); err != nil {
			w.handle.logger.Error("the last output of the container is not collected", "error", err)
		}
	}
}

// release closes the pipes, after the last docker logger has ended.
func (w *loggerWatch) release() {
	for _, pipe := range w.pipes {
		_ = pipe.Close()
	}
}

// run puts a new docker logger in the place of each one that ends, until ctx ends.
func (w *loggerWatch) run(ctx context.Context) {
	h := w.handle
	var inRow uint64
	since := time.Now()
	for {
		if !pluginutils.WaitExit(ctx, h.dloggerPluginClient) || ctx.Err() != nil {
			return
		}
		h.logger.Error("the docker logger process has ended")
		if !w.canRestart {
			w.emit("The process that collects the output of the container has ended. The output is lost until the task starts again")
			return
		}
		if time.Since(since) > loggerSteady {
			inRow = 0
		}
		if inRow == 0 {
			w.emit("The process that collects the output of the container has ended, starting another one")
		}
		for {
			if inRow > 0 {
				timer := time.NewTimer(helper.Backoff(loggerRestartWait, loggerRestartMaxWait, inRow-1))
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			inRow++
			err := w.replace()
			if err == nil {
				break
			}
			h.logger.Error("failed to start another docker logger process", "error", err)
		}
		since = time.Now()
		h.logger.Info("another docker logger process collects the output of the container")
	}
}

func (w *loggerWatch) replace() error {
	dlogger, client, err := w.start(takeOverFrom(w.handle.task))
	if err != nil {
		return err
	}
	w.handle.dlogger, w.handle.dloggerPluginClient = dlogger, client
	return nil
}

// stopLoggers ends the docker loggers of a container that no handle knows.
func stopLoggers(ctx context.Context, logger hclog.Logger, container string) error {
	_, err := (leftover.Search{Owner: func(args []string) bool {
		return len(args) == 3 && args[1] == docklog.PluginName && args[2] == container
	}}).Stop(ctx, logger, 0, "")
	return err
}
