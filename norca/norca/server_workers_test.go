// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

func TestWaitForWorkers(t *testing.T) {
	// stoppedAfter returns a worker whose run ends after d; a negative d
	// is a worker that never ends.
	stoppedAfter := func(d time.Duration) *Worker {
		w := &Worker{stopped: make(chan struct{})}
		switch {
		case d == 0:
			close(w.stopped)
		case d > 0:
			time.AfterFunc(d, func() { close(w.stopped) })
		}
		return w
	}

	cases := []struct {
		name  string
		after []time.Duration
		want  bool
	}{
		{name: "no workers", want: true},
		{name: "all stopped", after: []time.Duration{0, 0}, want: true},
		{name: "one stops a bit later", after: []time.Duration{0, 20 * time.Millisecond}, want: true},
		{name: "one never stops", after: []time.Duration{0, -1}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var workers []*Worker
			for _, d := range tc.after {
				workers = append(workers, stoppedAfter(d))
			}
			if got := waitForWorkers(workers, 2*time.Second); got != tc.want {
				t.Fatalf("waitForWorkers = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestServer_ShutdownWaitsForWorkers checks that the scheduling workers have
// ended when Shutdown returns, so none of them is left holding an evaluation
// it can no longer nack.
func TestServer_ShutdownWaitsForWorkers(t *testing.T) {
	s, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 2
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	s.workerLock.RLock()
	workers := make([]*Worker, len(s.workers))
	copy(workers, s.workers)
	s.workerLock.RUnlock()
	if len(workers) != 2 {
		t.Fatalf("%d workers, want 2", len(workers))
	}
	testutil.WaitForResult(func() (bool, error) {
		for _, w := range workers {
			if !w.IsStarted() && !w.IsPaused() {
				return false, nil
			}
		}
		return true, nil
	}, func(err error) { t.Fatalf("workers did not start: %v", err) })

	if err := s.Shutdown(); err != nil {
		t.Fatal(err)
	}
	for _, w := range workers {
		select {
		case <-w.Stopped():
		default:
			t.Fatalf("worker %s still runs after Shutdown (status %s)", w.ID(), w.GetStatus())
		}
	}
}

func TestDefaultConfig_WorkerShutdownTimeout(t *testing.T) {
	must.Eq(t, 30*time.Second, DefaultConfig().WorkerShutdownTimeout)
}

// TestServer_StopWorkersAndWait checks that the server waits for its workers
// as long as its configured worker_shutdown_timeout, and not at all for 0.
func TestServer_StopWorkersAndWait(t *testing.T) {
	// idleWorker is a worker without a run goroutine; it ends when its
	// stop is seen after d, and never for a negative d.
	idleWorker := func(t *testing.T, d time.Duration) *Worker {
		ctx, cancel := context.WithCancel(context.Background())
		w := &Worker{
			logger:   testlog.HCLogger(t),
			ctx:      ctx,
			cancelFn: cancel,
			stopped:  make(chan struct{}),
		}
		if d >= 0 {
			go func() {
				<-ctx.Done()
				time.Sleep(d)
				w.markStopped()
			}()
		}
		return w
	}

	cases := []struct {
		name    string
		timeout time.Duration
		after   time.Duration
		atLeast time.Duration
		below   time.Duration
		stopped bool
	}{
		{name: "waits until the workers end", timeout: 5 * time.Second, after: 50 * time.Millisecond,
			atLeast: 50 * time.Millisecond, below: 4 * time.Second, stopped: true},
		{name: "gives up after the timeout", timeout: 200 * time.Millisecond, after: -1,
			atLeast: 200 * time.Millisecond, below: 4 * time.Second},
		{name: "zero does not wait", timeout: 0, after: -1,
			below: 150 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conf := DefaultConfig()
			conf.WorkerShutdownTimeout = tc.timeout
			workers := []*Worker{idleWorker(t, tc.after), idleWorker(t, tc.after)}
			s := &Server{config: conf, logger: testlog.HCLogger(t), workers: workers}

			start := time.Now()
			s.stopWorkersAndWait()
			took := time.Since(start)

			must.GreaterEq(t, tc.atLeast, took)
			must.Less(t, tc.below, took)
			for _, w := range workers {
				status := w.GetStatus()
				must.True(t, status == WorkerStopping || status == WorkerStopped,
					must.Sprintf("every worker is told to stop, status %s", status))
				select {
				case <-w.Stopped():
					must.True(t, tc.stopped, must.Sprint("worker ended though it never stops"))
				default:
					must.False(t, tc.stopped, must.Sprint("worker still runs after the wait"))
				}
			}
		})
	}
}
