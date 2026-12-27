// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// fakeDaemon is a Docker daemon that answers with what handle writes. It keeps the
// requests, as "GET /containers/c1/json?size=1".
type fakeDaemon struct {
	url    string
	client *docker.Client
	mu     sync.Mutex
	calls  []string
}

func newFakeDaemon(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, call string)) *fakeDaemon {
	d := &fakeDaemon{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := r.Method + " " + r.URL.Path
		d.mu.Lock()
		d.calls = append(d.calls, r.Method+" "+r.URL.RequestURI())
		d.mu.Unlock()
		handle(w, r, call)
	}))
	t.Cleanup(srv.Close)
	client, err := docker.NewClient(srv.URL)
	must.NoError(t, err)
	d.client, d.url = client, srv.URL
	return d
}

func (d *fakeDaemon) count(call string) (n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.calls {
		if strings.HasPrefix(c, call) {
			n++
		}
	}
	return n
}

// hangUp ends the connection without an answer, as a daemon that is killed does.
func hangUp(w http.ResponseWriter) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

// driver returns a driver that uses the daemon.
func (d *fakeDaemon) driver(t *testing.T) *Driver {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	impl := NewDockerDriver(ctx, testlog.HCLogger(t)).(*Driver)
	impl.config = &DriverConfig{Endpoint: d.url, InfraImage: "pause:1"}
	impl.coordinator = newDockerCoordinator(&dockerCoordinatorConfig{ctx: ctx, client: d.client, logger: impl.logger})
	return impl
}

func fakeHandle(t *testing.T, d *fakeDaemon) *taskHandle {
	return &taskHandle{
		dockerClient: d.client, infinityClient: d.client, logger: testlog.HCLogger(t),
		task: &drivers.TaskConfig{ID: "t1"}, containerID: "c1",
		doneCh: make(chan bool), waitCh: make(chan struct{}), destroyed: make(chan struct{}),
	}
}

// The end of a connection to the daemon is not the end of the task.
func TestTaskHandle_DaemonAway(t *testing.T) {
	ci.Parallel(t)
	var mu sync.Mutex
	waits, away := 0, true
	d := newFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request, call string) {
		mu.Lock()
		defer mu.Unlock()
		switch call {
		case "POST /containers/c1/wait":
			waits++
			if waits < 4 {
				hangUp(w)
				return
			}
			away = false
			fmt.Fprintln(w, `{"StatusCode":3}`)
		case "GET /containers/c1/json":
			if away && waits%2 == 0 {
				hangUp(w)
				return
			}
			fmt.Fprintf(w, `{"Id":"c1","State":{"Running":%v,"ExitCode":3}}`, away)
		default:
			w.WriteHeader(http.StatusNotModified)
		}
	})
	h := fakeHandle(t, d)
	go h.run()
	select {
	case <-h.waitCh:
	case <-time.After(30 * time.Second):
		t.Fatal("no end of the task")
	}
	must.Eq(t, 3, h.ExitResult().ExitCode)
	must.Eq(t, 4, d.count("POST /containers/c1/wait"))
}

// The container has ended, or is gone, when the daemon is back.
func TestTaskHandle_EndedWhileDaemonAway(t *testing.T) {
	ci.Parallel(t)
	for _, gone := range []bool{false, true} {
		d := newFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request, call string) {
			switch {
			case call == "POST /containers/c1/wait":
				hangUp(w)
			case gone:
				http.Error(w, `{"message":"No such container: c1"}`, http.StatusNotFound)
			case call == "GET /containers/c1/json":
				fmt.Fprint(w, `{"Id":"c1","State":{"Running":false,"ExitCode":7}}`)
			default:
				w.WriteHeader(http.StatusNotModified)
			}
		})
		h := fakeHandle(t, d)
		h.run()
		if gone {
			must.ErrorContains(t, h.ExitResult().Err, "c1")
		} else {
			must.Eq(t, 7, h.ExitResult().ExitCode)
		}
	}
}

// A stop that the daemon did not get is made up for once it is back: the task runner has
// given up by then and waits for the end of the task.
func TestTaskHandle_KilledWhileDaemonAway(t *testing.T) {
	ci.Parallel(t)
	var mu sync.Mutex
	away, running := true, true
	stopped := make(chan struct{})
	d := newFakeDaemon(t, func(w http.ResponseWriter, r *http.Request, call string) {
		mu.Lock()
		defer mu.Unlock()
		if away {
			hangUp(w)
			return
		}
		switch call {
		case "POST /containers/c1/wait":
			if running {
				hangUp(w)
				return
			}
			fmt.Fprintln(w, `{"StatusCode":137}`)
		case "GET /containers/c1/json":
			fmt.Fprintf(w, `{"Id":"c1","State":{"Running":%v}}`, running)
		case "POST /containers/c1/stop":
			if running {
				must.Eq(t, "2", r.URL.Query().Get("t"))
				running = false
				close(stopped)
			}
			w.WriteHeader(http.StatusNoContent)
		}
	})
	h := fakeHandle(t, d)
	go h.run()
	must.Error(t, h.Kill(2*time.Second, ""))
	mu.Lock()
	away = false
	mu.Unlock()
	select {
	case <-h.waitCh:
	case <-time.After(30 * time.Second):
		t.Fatal("the task was not stopped")
	}
	<-stopped
	must.Eq(t, 137, h.ExitResult().ExitCode)
}

// proxy is a socket in front of that of Docker that can be switched off.
type proxy struct {
	mu    sync.Mutex
	down  bool
	conns map[net.Conn]bool
}

func newProxy(t *testing.T) (*proxy, string) {
	if runtime.GOOS == "windows" {
		t.Skip("needs the socket of Docker")
	}
	path := filepath.Join(t.TempDir(), "d.sock")
	l, err := net.Listen("unix", path)
	must.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	p := &proxy{conns: map[net.Conn]bool{}}
	go p.serve(l)
	return p, "unix://" + path
}

func (p *proxy) serve(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		down := p.down
		p.conns[c] = true
		p.mu.Unlock()
		if down {
			_ = c.Close()
			continue
		}
		go func() {
			defer c.Close()
			up, err := net.Dial("unix", "/var/run/docker.sock")
			if err != nil {
				return
			}
			defer up.Close()
			go func() {
				_, _ = io.Copy(up, c)
				_ = up.(*net.UnixConn).CloseWrite()
			}()
			_, _ = io.Copy(c, up)
		}()
	}
}

func (p *proxy) set(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	if down {
		for c := range p.conns {
			_ = c.Close()
		}
		clear(p.conns)
	}
}

func isRunning(client *docker.Client, id string) bool {
	c, err := client.InspectContainerWithOptions(docker.InspectContainerOptions{ID: id})
	return err == nil && c.State.Running
}

// The daemon is away for a moment and its containers go on. The task goes on as well,
// and when it can't be destroyed the reconciler removes its container.
func TestDockerDriver_DaemonAway(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	client := newTestDockerClient(t)
	p, endpoint := newProxy(t)
	d := dockerDriverHarness(t, map[string]any{"endpoint": endpoint,
		"gc": map[string]any{"image": false, "dangling_containers": map[string]any{"enabled": false}}})
	cfg := newTaskConfig("", busyboxLongRunningCmd)
	task := &drivers.TaskConfig{ID: uuid.Generate(), Name: "web", AllocID: uuid.Generate(), Resources: basicResources}
	must.NoError(t, task.EncodeConcreteDriverConfig(&cfg))
	defer d.MkAllocDir(task, true)()
	copyImage(t, task.TaskDir(), "busybox.tar")
	_, _, err := d.StartTask(task)
	must.NoError(t, err)
	impl := d.Impl().(*Driver)
	h, _ := impl.tasks.Get(task.ID)
	defer func() { _ = client.RemoveContainer(docker.RemoveContainerOptions{ID: h.containerID, Force: true}) }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	end, err := impl.WaitTask(ctx, task.ID)
	must.NoError(t, err)
	p.set(true)
	select {
	case result := <-end:
		t.Fatalf("the task ended: %+v", result)
	case <-time.After(3 * time.Second):
	}
	p.set(false)
	must.True(t, isRunning(client, h.containerID))
	select {
	case result := <-end:
		t.Fatalf("the task ended: %+v", result)
	case <-time.After(3 * time.Second):
	}

	p.set(true)
	must.Error(t, d.DestroyTask(task.ID, true))
	_, tracked := impl.tasks.Get(task.ID)
	must.False(t, tracked)
	select {
	case <-h.waitCh:
	case <-time.After(20 * time.Second):
		t.Fatal("the driver still waits for the container")
	}
	p.set(false)
	must.True(t, isRunning(client, h.containerID))
	r := newReconciler(impl)
	r.config.CreationGrace = 0
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return r.removeDanglingContainersIteration() == nil && !isRunning(client, h.containerID)
	}), wait.Timeout(20*time.Second), wait.Gap(time.Second)))
}
