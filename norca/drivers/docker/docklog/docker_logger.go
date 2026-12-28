// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docklog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	docker "github.com/fsouza/go-dockerclient"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-multierror"

	"github.com/bacanoo-io/norca/norca/client/lib/fifo"
)

// DockerLogger is a small utility to forward logs from a docker container to a target
// destination
type DockerLogger interface {
	Start(*StartOpts) error
	Stop() error
}

// StartOpts are the options needed to start docker log monitoring
type StartOpts struct {
	// Endpoint sets the docker client endpoint, defaults to environment if not set
	Endpoint string

	// ContainerID of the container to monitor logs for
	ContainerID string
	TTY         bool

	// Stdout path to fifo
	Stdout string
	//Stderr path to fifo
	Stderr string

	// StartTime is the Unix time that the docker logger should fetch logs beginning
	// from
	StartTime int64

	// TLS settings for docker client
	TLSCert string
	TLSKey  string
	TLSCA   string
}

const (
	// Overlap is by how much a logger that takes over begins before the last
	// output that was collected: what was on its way then comes once more
	// rather than not at all (Norca).
	Overlap = 10 * time.Second

	// drainTimeout is how long Stop waits for the output that Docker still has.
	drainTimeout = 5 * time.Second

	// inspectTimeout is how long the daemon has to say whether the container runs.
	inspectTimeout = 30 * time.Second
)

// NewDockerLogger returns an implementation of the DockerLogger interface
func NewDockerLogger(logger hclog.Logger) DockerLogger {
	return &dockerLogger{
		logger:   logger,
		stopping: make(chan struct{}),
		doneCh:   make(chan interface{}),
	}
}

// dockerLogger implements the DockerLogger interface
type dockerLogger struct {
	logger hclog.Logger

	stdout  io.WriteCloser
	stderr  io.WriteCloser
	stdLock sync.Mutex // guards the pipes and cancelCtx

	cancelCtx context.CancelFunc // set by Start
	stopping  chan struct{}      // closed by the first Stop
	stopOnce  sync.Once
	doneCh    chan interface{} // closed when no more output comes
}

// Start log monitoring. A logger is started once.
func (d *dockerLogger) Start(opts *StartOpts) error {
	d.stdLock.Lock()
	defer d.stdLock.Unlock()
	if d.cancelCtx != nil {
		return errors.New("the docker logger has been started already")
	}

	client, err := d.getDockerClient(opts)
	if err != nil {
		return fmt.Errorf("failed to open docker client: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	d.cancelCtx = cancel

	go func() {
		defer close(d.doneCh)

		stdout, stderr, err := d.openStreams(ctx, opts)
		if err != nil {
			d.logger.Error("log streaming ended with terminal error", "error", err)
			return
		}
		d.collect(ctx, client, opts, stdout, stderr)
	}()
	return nil

}

// collect copies the output of the container until the container has ended and
// all of its output is there, it does not exist any more, or the context ends.
// After every other error it asks again, for the output since the last that it
// got (Norca).
func (d *dockerLogger) collect(ctx context.Context, client *docker.Client, opts *StartOpts, stdout, stderr io.Writer) {
	var received atomic.Int64 // the time of the last output
	since := opts.StartTime
	backoff := 0.0
	stopping := d.stopping

	for {
		before := received.Load()
		// An output that cannot be handed over ends the request. The client would else
		// read the answer to its end first, which comes with that of the container.
		logsCtx, giveUp := context.WithCancelCause(ctx)
		note := func(w io.Writer) io.Writer { return &notingWriter{w: w, last: &received, failed: giveUp} }
		err := client.Logs(docker.LogsOptions{
			Context:      logsCtx,
			Container:    opts.ContainerID,
			OutputStream: note(stdout),
			ErrorStream:  note(stderr),
			Since:        since,
			Follow:       true,
			Stdout:       true,
			Stderr:       true,

			// When running in TTY, we must use a raw terminal.
			// If not, we set RawTerminal to false to allow docker client
			// to interpret special stdout/stderr messages
			RawTerminal: opts.TTY,
		})
		if err != nil && logsCtx.Err() != nil {
			err = context.Cause(logsCtx)
		}
		giveUp(nil)
		if ctx.Err() != nil {
			// If context is terminated then we can safely break the loop
			return
		}
		if isLoggingTerminalError(err) {
			d.logger.Error("log streaming ended with terminal error", "error", err)
			return
		}

		running, inspectErr := isRunning(ctx, client, opts.ContainerID)
		var gone *docker.NoSuchContainer
		if errors.As(inspectErr, &gone) {
			if err != nil {
				d.logger.Warn("log streaming ended, the container does not exist any more", "error", err)
			}
			return
		}
		if err == nil && inspectErr == nil && !running {
			return
		}

		if last := received.Load(); last != before {
			backoff = 0.0
			since = last
			if err != nil {
				// Output was cut off. A stream that ends well was
				// read whole, and some logging drivers end each one.
				since -= int64(Overlap / time.Second)
			}
			since = max(since, opts.StartTime)
		}
		backoff = nextBackoff(backoff)
		wait := time.Duration(backoff * float64(time.Second))
		if err := cmp.Or(err, inspectErr); err != nil {
			d.logger.Error("log streaming ended with error", "error", err, "retry_in", wait)
		}

		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-stopping:
			// The container has ended: one more try at once, as Stop
			// does not wait for long. The next ones wait again.
			stopping = nil
		case <-ctx.Done():
		}
		timer.Stop()
		if ctx.Err() != nil {
			return
		}
	}
}

// notingWriter notes the time of the last write, as Unix time, and tells of a write that
// failed.
type notingWriter struct {
	w      io.Writer
	last   *atomic.Int64
	failed context.CancelCauseFunc
}

func (n *notingWriter) Write(p []byte) (int, error) {
	written, err := n.w.Write(p)
	if err != nil {
		n.failed(err)
		return written, err
	}
	n.last.Store(time.Now().Unix())
	return written, nil
}

func isRunning(ctx context.Context, client *docker.Client, id string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	container, err := client.InspectContainerWithOptions(docker.InspectContainerOptions{Context: ctx, ID: id})
	if err != nil {
		return false, err
	}
	return container.State.Running, nil
}

// openStreams open logger stdout/stderr; should be called in a background goroutine to avoid locking up
// process to avoid locking goroutine process
func (d *dockerLogger) openStreams(ctx context.Context, opts *StartOpts) (stdout, stderr io.WriteCloser, err error) {
	d.stdLock.Lock()
	stdoutF, stderrF := d.stdout, d.stderr
	d.stdLock.Unlock()

	if stdoutF != nil && stderrF != nil {
		return stdoutF, stderrF, nil
	}

	// opening a fifo may block indefinitely until a reader end opens, so
	// we preform open() without holding the stdLock, so Stop and interleave.
	// This a defensive measure - logmon (the reader end) should be up and
	// started before dockerLogger is started
	if stdoutF == nil {
		stdoutF, err = fifo.OpenWriter(opts.Stdout)
		if err != nil {
			return nil, nil, err
		}
	}

	if stderrF == nil {
		stderrF, err = fifo.OpenWriter(opts.Stderr)
		if err != nil {
			// clean room bugfix: close the already opened stdout fifo, it leaked when opening stderr failed.
			stdoutF.Close()
			return nil, nil, err
		}
	}

	if ctx.Err() != nil {
		// Stop was called and don't need files anymore
		stdoutF.Close()
		stderrF.Close()
		return nil, nil, ctx.Err()
	}

	d.stdLock.Lock()
	d.stdout, d.stderr = stdoutF, stderrF
	d.stdLock.Unlock()

	return stdoutF, stderrF, nil
}

// Stop log monitoring. It is called when the container has ended, and waits a
// short time for the rest of the output.
func (d *dockerLogger) Stop() error {
	d.stdLock.Lock()
	cancel := d.cancelCtx
	d.stdLock.Unlock()

	if cancel != nil {
		d.stopOnce.Do(func() { close(d.stopping) })
		select {
		case <-d.doneCh:
		case <-time.After(drainTimeout):
			d.logger.Warn("the last output of the container was not collected in time", "waited", drainTimeout)
		}
		cancel()
	}

	d.stdLock.Lock()
	stdout, stderr := d.stdout, d.stderr
	d.stdLock.Unlock()

	if stdout != nil {
		stdout.Close()
	}
	if stderr != nil {
		stderr.Close()
	}
	return nil
}

func (d *dockerLogger) getDockerClient(opts *StartOpts) (*docker.Client, error) {
	var err error
	var merr multierror.Error
	var newClient *docker.Client

	// Default to using whatever is configured in docker.endpoint. If this is
	// not specified we'll fall back on NewClientFromEnv which reads config from
	// the DOCKER_* environment variables DOCKER_HOST, DOCKER_TLS_VERIFY, and
	// DOCKER_CERT_PATH. This allows us to lock down the config in production
	// but also accept the standard ENV configs for dev and test.
	if opts.Endpoint != "" {
		if opts.TLSCert+opts.TLSKey+opts.TLSCA != "" {
			d.logger.Debug("using TLS client connection to docker", "endpoint", opts.Endpoint)
			newClient, err = docker.NewTLSClient(opts.Endpoint, opts.TLSCert, opts.TLSKey, opts.TLSCA)
			if err != nil {
				merr.Errors = append(merr.Errors, err)
			}
		} else {
			d.logger.Debug("using plaintext client connection to docker", "endpoint", opts.Endpoint)
			newClient, err = docker.NewClient(opts.Endpoint)
			if err != nil {
				merr.Errors = append(merr.Errors, err)
			}
		}
	} else {
		d.logger.Debug("using client connection initialized from environment")
		newClient, err = docker.NewClientFromEnv()
		if err != nil {
			merr.Errors = append(merr.Errors, err)
		}
	}

	return newClient, merr.ErrorOrNil()
}

func isLoggingTerminalError(err error) bool {
	if err == nil {
		return false
	}

	if apiErr, ok := err.(*docker.Error); ok {
		switch apiErr.Status {
		case 501:
			return true
		}
	}

	terminals := []string{
		"configured logging driver does not support reading",
	}

	for _, c := range terminals {
		if strings.Contains(err.Error(), c) {
			return true
		}
	}

	return false
}

// nextBackoff returns the next backoff period in seconds given current backoff
func nextBackoff(backoff float64) float64 {
	if backoff < 0.5 {
		backoff = 0.5
	}

	backoff = backoff * 1.15 * (1.0 + rand.Float64())
	if backoff > 120 {
		backoff = 120
	} else if backoff < 0.5 {
		backoff = 0.5
	}

	return backoff
}
