// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docklog

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-plugin"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
)

// memoryLog takes the place of the pipe to the log collector.
type memoryLog struct {
	lock   sync.Mutex
	buf    bytes.Buffer
	closed bool
}

func (m *memoryLog) Write(p []byte) (int, error) {
	m.lock.Lock()
	defer m.lock.Unlock()
	if m.closed {
		return 0, fmt.Errorf("closed")
	}
	return m.buf.Write(p)
}

func (m *memoryLog) Close() error {
	m.lock.Lock()
	defer m.lock.Unlock()
	m.closed = true
	return nil
}

func (m *memoryLog) String() string {
	m.lock.Lock()
	defer m.lock.Unlock()
	return m.buf.String()
}

// sendOutput sends s as output of the container, in the format of the daemon.
func sendOutput(w http.ResponseWriter, s string) {
	b := make([]byte, 8, 8+len(s))
	b[0] = 1 // stdout
	binary.BigEndian.PutUint32(b[4:], uint32(len(s)))
	_, _ = w.Write(append(b, s...))
	w.(http.Flusher).Flush()
}

// breakConnection ends the stream as a daemon does that is stopped.
func breakConnection(w http.ResponseWriter) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

func sinceOf(r *http.Request) int64 {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	return since
}

// startLogger starts a logger against a daemon that answers with the two functions.
func startLogger(t *testing.T, startTime int64, logs, inspect http.HandlerFunc) (*dockerLogger, *memoryLog) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/logs") {
			logs(w, r)
			return
		}
		inspect(w, r)
	}))

	out := &memoryLog{}
	d := NewDockerLogger(testlog.HCLogger(t)).(*dockerLogger)
	d.stdout, d.stderr = out, &memoryLog{}
	must.NoError(t, d.Start(&StartOpts{
		Endpoint:    strings.Replace(srv.URL, "http://", "tcp://", 1),
		ContainerID: "c1",
		StartTime:   startTime,
	}))
	t.Cleanup(func() {
		d.cancelCtx()
		<-d.doneCh
		srv.CloseClientConnections()
		srv.Close()
	})
	return d, out
}

func containerState(running bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"Id":"c1","State":{"Running":%t}}`, running)
	}
}

func waitForOutput(t *testing.T, out *memoryLog, want string) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return strings.Contains(out.String(), want) }),
		wait.Timeout(15*time.Second), wait.Gap(10*time.Millisecond),
	))
}

func waitForEnd(t *testing.T, d *dockerLogger) {
	t.Helper()
	select {
	case <-d.doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("the logger does not end")
	}
}

// recordingLogger keeps the options that arrive in the process of the logger.
type recordingLogger struct{ opts *StartOpts }

func (r *recordingLogger) Start(opts *StartOpts) error { r.opts = opts; return nil }
func (r *recordingLogger) Stop() error                 { return nil }

func TestDockerLogger_StartOptsArrive(t *testing.T) {
	impl := &recordingLogger{}
	client, _ := plugin.TestPluginGRPCConn(t, false, map[string]plugin.Plugin{PluginName: NewPlugin(impl)})
	defer client.Close() // stops the server too
	raw, err := client.Dispense(PluginName)
	must.NoError(t, err)

	opts := &StartOpts{
		Endpoint: "endpoint", ContainerID: "c1", TTY: true, Stdout: "out", Stderr: "err",
		StartTime: 1766800000, TLSCert: "cert", TLSKey: "key", TLSCA: "ca",
	}
	must.NoError(t, raw.(DockerLogger).Start(opts))
	must.Eq(t, opts, impl.opts)
}

// The driver stops the logger as soon as the container has ended. The daemon
// may still have output then.
func TestDockerLogger_StopWaitsForTheRest(t *testing.T) {
	d, out := startLogger(t, 0, func(w http.ResponseWriter, _ *http.Request) {
		sendOutput(w, "first\n")
		time.Sleep(500 * time.Millisecond)
		sendOutput(w, "last\n")
	}, containerState(false))

	waitForOutput(t, out, "first\n")
	must.NoError(t, d.Stop())
	must.Eq(t, "first\nlast\n", out.String())
}

// A stream that does not end holds up the end of the task for a short time only.
func TestDockerLogger_StopWaitIsLimited(t *testing.T) {
	d, out := startLogger(t, 0, func(w http.ResponseWriter, r *http.Request) {
		sendOutput(w, "first\n")
		<-r.Context().Done()
	}, containerState(false))

	waitForOutput(t, out, "first\n")
	start := time.Now()
	must.NoError(t, d.Stop())
	must.Less(t, 2*drainTimeout, time.Since(start))
	waitForEnd(t, d)
}

// The stream breaks while the container ends, and the logger waits for its next
// try when it is stopped.
func TestDockerLogger_StopWhileItWaits(t *testing.T) {
	var calls atomic.Int32
	d, out := startLogger(t, 0, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 4 {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		sendOutput(w, "last\n")
	}, containerState(false))

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return calls.Load() == 3 }),
		wait.Timeout(15*time.Second), wait.Gap(time.Millisecond)))
	must.NoError(t, d.Stop())
	must.Eq(t, "last\n", out.String())
}

// What the container writes between the break of the stream and the next try
// must not be skipped.
func TestDockerLogger_BrokenStreamGoesOn(t *testing.T) {
	var calls, broken, since atomic.Int64
	_, out := startLogger(t, 0, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			sendOutput(w, "before\n")
			broken.Store(time.Now().Unix())
			breakConnection(w)
		case 2, 3:
			http.Error(w, "busy", http.StatusInternalServerError)
		default:
			since.Store(sinceOf(r))
			sendOutput(w, "after\n")
			<-r.Context().Done()
		}
	}, containerState(true))

	waitForOutput(t, out, "after\n")
	must.LessEq(t, broken.Load(), since.Load())
	must.GreaterEq(t, broken.Load()-int64(2*Overlap/time.Second), since.Load())
}

// A break before any output does not change where the logger begins.
func TestDockerLogger_BrokenStreamKeepsStartTime(t *testing.T) {
	const startTime = 1766800000
	var calls, since atomic.Int64
	_, out := startLogger(t, startTime, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			breakConnection(w)
			return
		}
		since.Store(sinceOf(r))
		sendOutput(w, "line\n")
		<-r.Context().Done()
	}, containerState(true))

	waitForOutput(t, out, "line\n")
	must.Eq(t, startTime, since.Load())
}

// A daemon that cannot say whether the container runs does not end the
// collection of its output.
func TestDockerLogger_InspectFails(t *testing.T) {
	var logs, inspects atomic.Int32
	_, out := startLogger(t, 0, func(w http.ResponseWriter, r *http.Request) {
		if logs.Add(1) == 1 {
			sendOutput(w, "first\n")
			return
		}
		sendOutput(w, "second\n")
		<-r.Context().Done()
	}, func(w http.ResponseWriter, r *http.Request) {
		if inspects.Add(1) == 1 {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		containerState(true)(w, r)
	})

	waitForOutput(t, out, "second\n")
}

func TestDockerLogger_EndsWithContainer(t *testing.T) {
	gone := func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "No such container: c1", http.StatusNotFound)
	}
	t.Run("ended", func(t *testing.T) {
		d, out := startLogger(t, 0, func(w http.ResponseWriter, _ *http.Request) {
			sendOutput(w, "line\n")
		}, containerState(false))
		waitForEnd(t, d)
		must.Eq(t, "line\n", out.String())
	})
	t.Run("removed", func(t *testing.T) {
		d, _ := startLogger(t, 0, gone, gone)
		waitForEnd(t, d)
	})
}

// A logger collects for one container: a second start is refused, and the first goes on.
func TestDockerLogger_StartTwice(t *testing.T) {
	d, out := startLogger(t, 0, func(w http.ResponseWriter, r *http.Request) {
		sendOutput(w, "one\n")
		<-r.Context().Done()
	}, containerState(true))
	waitForOutput(t, out, "one")
	must.ErrorContains(t, d.Start(&StartOpts{Endpoint: "tcp://127.0.0.1:1", ContainerID: "c2"}), "already")
}
