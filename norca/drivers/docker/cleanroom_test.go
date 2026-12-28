// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/testutil"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"
)

func TestStopTimeoutSeconds(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		in  time.Duration
		exp uint
	}{
		{0, 0},
		{-time.Second, 0},
		{time.Millisecond, 1},
		{500 * time.Millisecond, 1},
		{time.Second, 1},
		{5900 * time.Millisecond, 6},
		{30 * time.Second, 30},
	}
	for _, c := range cases {
		must.Eq(t, c.exp, stopTimeoutSeconds(c.in), must.Sprintf("kill timeout %v", c.in))
	}
}

func TestAuthIsEmpty(t *testing.T) {
	ci.Parallel(t)

	must.True(t, authIsEmpty(nil))
	must.True(t, authIsEmpty(&docker.AuthConfiguration{}))
	must.False(t, authIsEmpty(&docker.AuthConfiguration{Username: "u"}))
	must.False(t, authIsEmpty(&docker.AuthConfiguration{ServerAddress: "r"}))
	must.False(t, authIsEmpty(&docker.AuthConfiguration{IdentityToken: "t"}))
	must.False(t, authIsEmpty(&docker.AuthConfiguration{RegistryToken: "t"}))
}

func TestBindWithLabel(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, "/a:/b", bindWithLabel("/a:/b", "", ""))
	must.Eq(t, "/a:/b:ro", bindWithLabel("/a:/b", "ro", ""))
	must.Eq(t, "/a:/b:z", bindWithLabel("/a:/b", "", "z"))
	must.Eq(t, "/a:/b:ro,z", bindWithLabel("/a:/b", "ro", "z"))
}

func TestPullKey(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, "foo", pullKey("foo", nil))
	must.Eq(t, "foo", pullKey("foo", &docker.AuthConfiguration{}))

	a := pullKey("foo", &docker.AuthConfiguration{Username: "a", Password: "x"})
	b := pullKey("foo", &docker.AuthConfiguration{Username: "b", Password: "x"})
	must.NotEq(t, "foo", a)
	must.NotEq(t, a, b)
	must.Eq(t, a, pullKey("foo", &docker.AuthConfiguration{Username: "a", Password: "x"}))
	must.StrNotContains(t, a, "x")
}

// TestDockerCoordinator_PullImage_KeepsNewerFuture asserts a waiter does not
// delete a future registered for the same image after its own pull finished.
func TestDockerCoordinator_PullImage_KeepsNewerFuture(t *testing.T) {
	ci.Parallel(t)

	image := "foo"
	coordinator := newDockerCoordinator(&dockerCoordinatorConfig{
		ctx:    context.Background(),
		logger: testlog.HCLogger(t),
		client: newMockImageClient(map[string]string{}, 0),
	})

	// a pull already in flight, joined by the caller below
	old := newPullFuture(func() {})
	coordinator.pullFutures[image] = old

	done := make(chan struct{})
	go func() {
		defer close(done)
		coordinator.PullImage(image, nil, uuid.Generate(), noopLogEventFn, time.Minute, time.Minute)
	}()

	testutil.WaitForResult(func() (bool, error) {
		coordinator.pullLoggerLock.RLock()
		defer coordinator.pullLoggerLock.RUnlock()
		return len(coordinator.pullLoggers[image]) == 1, nil
	}, func(err error) {
		t.Fatal("caller did not join the pull")
	})

	// finish the old pull and, before the caller wakes, have a new pull of the
	// same image registered
	newer := newPullFuture(func() {})
	coordinator.imageLock.Lock()
	old.set("id", nil)
	coordinator.pullFutures[image] = newer
	coordinator.imageLock.Unlock()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("PullImage did not return")
	}

	coordinator.imageLock.Lock()
	defer coordinator.imageLock.Unlock()
	must.Eq(t, newer, coordinator.pullFutures[image])
}

// TestDriver_WaitTask_NoReader asserts the wait goroutine finishes even when
// the caller never reads the result.
func TestDriver_WaitTask_NoReader(t *testing.T) {
	ci.Parallel(t)

	d := &Driver{tasks: newTaskStore()}
	h := &taskHandle{waitCh: make(chan struct{})}
	d.tasks.Set("task", h)

	ctx, cancel := context.WithCancel(context.Background())
	ch, err := d.WaitTask(ctx, "task")
	must.NoError(t, err)
	cancel()

	// the result is buffered and the channel closed without any reader
	testutil.WaitForResult(func() (bool, error) {
		return len(ch) == 1, nil
	}, func(err error) {
		t.Fatal("wait result was not buffered")
	})
	res := <-ch
	must.ErrorIs(t, res.Err, context.Canceled)
	_, ok := <-ch
	must.False(t, ok)
}

// TestDriver_DockerStatsCollector_EarlyTimer asserts stats are still emitted
// when the interval timer fires before docker sent the first stats.
func TestDriver_DockerStatsCollector_EarlyTimer(t *testing.T) {
	ci.Parallel(t)

	src := make(chan *docker.Stats)
	defer close(src)
	dst, recvCh := newStatsChanPipe()
	defer dst.close()

	go dockerStatsCollector(dst, src, time.Millisecond)

	// let the timer fire with no stats received yet
	time.Sleep(50 * time.Millisecond)
	src <- &docker.Stats{}

	select {
	case ru := <-recvCh:
		must.NotNil(t, ru)
	case <-time.After(5 * time.Second):
		t.Fatal("no stats emitted after the timer fired early")
	}
}

// An exec ends with its context, although the daemon keeps the connection of
// a command that writes nothing.
func TestDriver_ExecTaskStreaming_EndOfContext(t *testing.T) {
	ci.Parallel(t)

	started := make(chan struct{})
	closed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/start") {
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"Id":"e1"}`)
			return
		}
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(conn, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		close(started)
		// the command keeps running when its input has ended
		_, _ = io.Copy(io.Discard, buf)
		for { // it sees the end of the connection when it writes
			if _, err := conn.Write([]byte{1, 0, 0, 0, 0, 0, 0, 0}); err != nil {
				close(closed)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}))
	defer srv.Close()

	d := NewDockerDriver(context.Background(), testlog.HCLogger(t)).(*Driver)
	d.config.Endpoint = strings.Replace(srv.URL, "http://", "tcp://", 1)
	d.tasks.Set("task", &taskHandle{containerID: "c1"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdin, _ := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := d.ExecTaskStreaming(ctx, "task", &drivers.ExecOptions{
			Command: []string{"sh"},
			Stdin:   stdin, Stdout: discard{}, Stderr: discard{},
		})
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		must.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the exec goes on after its context")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection to the daemon is open")
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
func (discard) Close() error                { return nil }

type writeCloser struct{ io.Writer }

func (writeCloser) Close() error { return nil }

// The exit code of a command arrives also when its input is still open at its end,
// as in every session with a terminal.
func TestDriver_ExecTaskStreaming_OpenInput(t *testing.T) {
	ci.Parallel(t)

	daemon := newFakeDaemon(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"Id":"e1"}`)
		case strings.HasSuffix(r.URL.Path, "/json"):
			fmt.Fprint(w, `{"ID":"e1","Running":false,"ExitCode":7}`)
		default:
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			fmt.Fprint(conn, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\ndone")
			conn.Close()
		}
	})
	d := daemon.driver(t)
	d.tasks.Set("task", &taskHandle{containerID: "c1"})

	pipe, input := io.Pipe()
	var out strings.Builder
	res, err := d.ExecTaskStreaming(context.Background(), "task", &drivers.ExecOptions{
		Command: []string{"true"},
		Tty:     true,
		Stdin:   slowClose{pipe},
		Stdout:  writeCloser{&out},
		Stderr:  discard{},
	})
	must.NoError(t, err)
	must.Eq(t, 7, res.ExitCode)
	must.Eq(t, "done", out.String())

	// nobody waits for the input any more
	_, err = input.Write([]byte("x"))
	must.ErrorIs(t, err, io.ErrClosedPipe)
}

// slowClose is an input whose reader has its error before Close returns.
type slowClose struct{ *io.PipeReader }

func (s slowClose) Close() error {
	defer time.Sleep(100 * time.Millisecond)
	return s.PipeReader.Close()
}
