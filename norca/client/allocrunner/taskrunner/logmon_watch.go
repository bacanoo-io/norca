// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/lib/fifo"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-plugin"
)

// While a task runs, the client watches the process that collects its output. When that
// process ends, another one takes its place at once. The client keeps the pipes of the
// task open meanwhile, so the task gets no error from a write: at most it waits, when a
// pipe is full. What the ended process had read and not written yet is lost.
//
// On Windows a pipe goes with the process that made it. There the client only tells that
// the output is lost until the task starts again.

const (
	// logmonRestartWait is the pause before the second new logmon in a row. Each further
	// one doubles it, up to logmonRestartMaxWait.
	logmonRestartWait    = time.Second
	logmonRestartMaxWait = time.Minute

	// logmonSteady is how long a logmon runs until the next end counts as the first one.
	logmonSteady = 10 * time.Minute

	// logmonGiveUp is how long the pipes are held while no new logmon starts. A task that
	// writes much stands still that long. After that its next write is an error, as it is
	// without a reader, and a start of the task begins with a new logmon.
	logmonGiveUp = time.Minute
)

var (
	_ interfaces.TaskPoststartHook = (*logmonHook)(nil)
	_ interfaces.TaskExitedHook    = (*logmonHook)(nil)
)

// Poststart begins to watch the logmon of the running task, also of one that ran before
// the client started.
func (h *logmonHook) Poststart(context.Context, *interfaces.TaskPoststartRequest, *interfaces.TaskPoststartResponse) error {
	if h.isLoggingDisabled() {
		return nil
	}
	h.stopWatch()

	h.lock.Lock()
	defer h.lock.Unlock()
	if h.logmonPluginClient == nil || h.startConfig == nil {
		return nil
	}

	// Not the context of the call: it ends when the task is killed, and a task that is
	// killed still writes.
	ctx, cancel := context.WithCancel(h.runner.shutdownCtx)
	pipes := h.holdPipes()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pipes.Close()
		h.watch(ctx, pipes)
	}()
	h.unwatch = func() {
		cancel()
		<-done
	}
	return nil
}

// Exited ends the watch: from here on Prestart and Stop look after logmon.
func (h *logmonHook) Exited(context.Context, *interfaces.TaskExitedRequest, *interfaces.TaskExitedResponse) error {
	h.stopWatch()
	return nil
}

// stopWatch ends the watch and waits for its end. The lock must not be held.
func (h *logmonHook) stopWatch() {
	h.lock.Lock()
	unwatch := h.unwatch
	h.unwatch = nil
	h.lock.Unlock()
	if unwatch != nil {
		unwatch()
	}
}

// watch puts a new logmon in the place of each one that ends, until ctx ends.
func (h *logmonHook) watch(ctx context.Context, pipes *heldPipes) {
	var restarts uint64 // in a row
	for {
		h.lock.Lock()
		client := h.logmonPluginClient
		h.lock.Unlock()

		since := time.Now()
		if !pluginutils.WaitExit(ctx, client) || ctx.Err() != nil {
			return
		}
		h.logger.Error("the process that collects the output of the task has ended")
		if !pipes.canRestart() {
			h.runner.EmitEvent(structs.NewTaskEvent(structs.TaskHookMessage).
				SetMessage("The process that collects the output of the task has ended. The output is lost until the task starts again"))
			return
		}

		if time.Since(since) > logmonSteady {
			restarts = 0
		}
		// One event for a row of them: a task keeps only its last events
		if restarts == 0 {
			h.runner.EmitEvent(structs.NewTaskEvent(structs.TaskHookMessage).
				SetMessage("The process that collects the output of the task has ended, starting another one"))
		} else if !sleep(ctx, helper.Backoff(logmonRestartWait, logmonRestartMaxWait, restarts-1)) {
			return
		}
		restarts++

		if !h.replaceLogmon(ctx, client, pipes) {
			return
		}
	}
}

// replaceLogmon starts a new logmon in the place of the one of client, and tries again
// when it fails. It returns false when ctx ended or no logmon could be started for long.
func (h *logmonHook) replaceLogmon(ctx context.Context, client *plugin.Client, pipes *heldPipes) bool {
	begin := time.Now()
	for attempt := uint64(0); ; attempt++ {
		err := h.startAnother(client)
		if err == nil {
			h.logger.Info("another process collects the output of the task", "after", time.Since(begin))
			return true
		}
		h.logger.Error("failed to start another process that collects the output of the task", "error", err)
		if time.Since(begin) > logmonGiveUp {
			_ = pipes.Close()
			h.runner.EmitEvent(structs.NewTaskEvent(structs.TaskHookFailed).
				SetMessage("No process could be started that collects the output of the task: " + err.Error()))
			return false
		}
		if !sleep(ctx, helper.Backoff(logmonRestartWait, logmonRestartMaxWait, attempt)) {
			return false
		}
	}
}

func (h *logmonHook) startAnother(ended *plugin.Client) error {
	h.lock.Lock()
	defer h.lock.Unlock()
	if h.logmonPluginClient == ended || h.logmonPluginClient.Exited() {
		if err := h.launchLogMon(nil); err != nil {
			return err
		}
	}
	config := *h.startConfig
	if h.limits != nil {
		config.MaxFiles, config.MaxFileSizeMB = h.limits.maxFiles, h.limits.maxFileSizeMB
	}
	if err := h.logmon.Start(&config); err != nil {
		return err
	}
	h.applied = logLimits{config.MaxFiles, config.MaxFileSizeMB}

	data, err := h.reattachData()
	if err == nil {
		err = h.runner.setHookData(h.Name(), data)
	}
	if err != nil {
		// It collects. A client that starts later does not find it and starts its own.
		h.logger.Error("failed to store the process that collects the output of the task", "error", err)
	}
	return nil
}

// heldPipes are the pipes of a running task, held open for reading.
type heldPipes struct {
	held []io.Closer
	err  error
	once sync.Once
}

func (h *logmonHook) holdPipes() *heldPipes {
	p := &heldPipes{}
	for _, path := range []string{h.config.stdoutFifo, h.config.stderrFifo} {
		pipe, err := fifo.HoldReader(path)
		if err != nil {
			p.err = err
			if !errors.Is(err, errors.ErrUnsupported) {
				h.logger.Warn("failed to hold a pipe of the task open", "path", path, "error", err)
			}
			continue
		}
		p.held = append(p.held, pipe)
	}
	return p
}

// canRestart reports whether another logmon can read the pipes.
func (p *heldPipes) canRestart() bool { return !errors.Is(p.err, errors.ErrUnsupported) }

func (p *heldPipes) Close() error {
	p.once.Do(func() {
		for _, pipe := range p.held {
			_ = pipe.Close()
		}
	})
	return nil
}

// sleep waits, and returns false when ctx ended first.
func sleep(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
