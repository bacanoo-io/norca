// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/http/httputil"
	neturl "net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"golang.org/x/time/rate"
)

// restartCluster is a server with a job, whose clients are played by the test: they only
// report that an allocation runs or has ended. A front server is between it and the command.
type restartCluster struct {
	t     *testing.T
	srv   *agent.TestAgent
	nodes []*structs.Node
	front *httptest.Server

	lock       sync.Mutex
	open, peak int            // connections of the command
	requests   map[string]int // by method and path
}

// newRestartCluster starts a job with so many allocations, for a system job one on each node.
// The agent takes maxConns connections of a client, or any number with 0. answer can answer a
// request in the place of the server.
func newRestartCluster(t *testing.T, maxConns int, jobType string, count int,
	answer func(c *restartCluster, w http.ResponseWriter, r *http.Request) bool) *restartCluster {
	srv, _, url := testServer(t, false, func(c *agent.Config) { c.Limits.HTTPMaxConnsPerClient = pointer.Of(maxConns) })
	c := &restartCluster{t: t, srv: srv, requests: map[string]int{}}

	job, nodes := mock.Job(), 1
	job.ID, job.Constraints, job.Update = "test", nil, structs.UpdateStrategy{}
	tg := job.TaskGroups[0]
	tg.Count, tg.Networks, tg.Update, tg.Constraints, tg.Tasks[0].Services = count, nil, nil, nil, nil
	tg.Tasks[0].Resources = &structs.Resources{CPU: 20, MemoryMB: 10}
	if jobType == structs.JobTypeSystem {
		job.Type, nodes, tg.Count = jobType, count, 1
		tg.ReschedulePolicy, tg.Migrate = nil, nil
		tg.Tasks[0].Affinities, tg.Affinities, job.Affinities, tg.Spreads, job.Spreads = nil, nil, nil, nil, nil
	}
	for range nodes {
		node := mock.Node()
		node.NodeResources.Cpu.CpuShares, node.NodeResources.Memory.MemoryMB = 100000, 100000
		node.NodeResources.Disk.DiskMB = 1000000
		c.nodes = append(c.nodes, node)
		c.rpc("Node.Register", &structs.NodeRegisterRequest{Node: node, WriteRequest: c.write(node)}, &structs.NodeUpdateResponse{})
		c.rpc("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{NodeID: node.ID, Status: structs.NodeStatusReady,
			WriteRequest: c.write(node)}, &structs.NodeUpdateResponse{})
	}
	c.rpc("Job.Register", &structs.JobRegisterRequest{Job: job, WriteRequest: structs.WriteRequest{Region: "global",
		Namespace: job.Namespace}}, &structs.JobRegisterResponse{})
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return c.clients() == count }),
		wait.Timeout(30*time.Second), wait.Gap(20*time.Millisecond)))

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				c.clients()
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-stopped })

	target, err := neturl.Parse(url)
	must.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	c.front = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.lock.Lock()
		c.requests[r.Method+" "+r.URL.Path]++
		c.lock.Unlock()
		if answer == nil || !answer(c, w, r) {
			proxy.ServeHTTP(w, r)
		}
	}))
	c.front.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		c.lock.Lock()
		defer c.lock.Unlock()
		switch state {
		case http.StateNew:
			c.open++
			c.peak = max(c.peak, c.open)
		case http.StateClosed, http.StateHijacked:
			c.open--
		}
	}
	c.front.Start()
	t.Cleanup(func() {
		c.front.CloseClientConnections()
		c.front.Close()
	})
	return c
}

func (c *restartCluster) write(node *structs.Node) structs.WriteRequest {
	return structs.WriteRequest{Region: "global", AuthToken: node.SecretID}
}

func (c *restartCluster) rpc(method string, req, resp any) {
	c.t.Helper()
	must.NoError(c.t, c.srv.Agent.Server().RPC(method, req, resp), must.Sprint(method))
}

// clients reports what the servers want of the allocations as done, and returns how many run.
func (c *restartCluster) clients() int {
	running := 0
	for _, node := range c.nodes {
		allocs, err := c.srv.Agent.Server().State().AllocsByNode(nil, node.ID)
		if err != nil {
			continue
		}
		for _, a := range allocs {
			want := structs.AllocClientStatusRunning
			if a.ServerTerminalStatus() {
				want = structs.AllocClientStatusComplete
			}
			if a.ClientStatus != want {
				a = a.Copy()
				a.ClientStatus = want
				// The next round repeats one that failed
				_ = c.srv.Agent.Server().RPC("Node.UpdateAlloc", &structs.AllocUpdateRequest{
					Alloc: []*structs.Allocation{a}, WriteRequest: c.write(node)}, &structs.GenericResponse{})
			} else if want == structs.AllocClientStatusRunning {
				running++
			}
		}
	}
	return running
}

// restart runs the command. It returns the exit code and what the command wrote as errors.
func (c *restartCluster) restart(args ...string) (int, string) {
	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: &cli.ConcurrentUi{Ui: ui}}, refusedPause: 50 * time.Millisecond}
	code := cmd.Run(append(append([]string{"-address", c.front.URL, "-yes"}, args...), "test"))
	return code, ui.ErrorWriter.String()
}

// count returns how many requests had the method, and a path with the end.
func (c *restartCluster) count(method, end string) int {
	c.lock.Lock()
	defer c.lock.Unlock()
	sum := 0
	for request, n := range c.requests {
		if strings.HasPrefix(request, method+" ") && strings.HasSuffix(request, end) {
			sum += n
		}
	}
	return sum
}

// inPlace plays the clients for a restart in place, which takes a moment.
func inPlace(_ *restartCluster, w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasSuffix(r.URL.Path, "/restart") {
		return false
	}
	time.Sleep(200 * time.Millisecond)
	fmt.Fprint(w, "{}")
	return true
}

// An agent limits the connections of a client address, also those of other programs there. So
// the command has few of them, whatever the batch size is.
func TestJobRestartCommand_Run_connections(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name, jobType string
		count, limit  int // the limit has room for connections that the server closes late
		args          []string
	}{
		{"reschedule", structs.JobTypeService, 40, 24, []string{"-reschedule", "-batch-size", "40"}},
		{"reschedule in batches", structs.JobTypeService, 40, 24, []string{"-reschedule", "-batch-size", "14"}},
		{"reschedule a system job", structs.JobTypeSystem, 40, 24, []string{"-reschedule", "-batch-size", "40"}},
		{"in place", structs.JobTypeService, 70, 55, []string{"-batch-size", "100%"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			c := newRestartCluster(t, 0, tc.jobType, tc.count, inPlace)
			start := time.Now()
			code, stderr := c.restart(tc.args...)
			must.Zero(t, code, must.Sprint(stderr))
			end := "/stop"
			if tc.name == "in place" {
				end = "/restart"
			}
			must.Eq(t, tc.count, c.count(http.MethodPut, end))
			c.lock.Lock()
			defer c.lock.Unlock()
			t.Logf("at most %d connections, %v", c.peak, time.Since(start))
			must.LessEq(t, tc.limit, c.peak, must.Sprint("connections"))
		})
	}
}

// Other programs can use up the connections or requests of the address. A refused request is
// repeated, so the restart goes on, and nothing is done twice.
func TestJobRestartCommand_Run_refused(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name, jobType, end string
		args               []string
	}{
		{"reschedule", structs.JobTypeService, "/stop", []string{"-reschedule", "-batch-size", "3"}},
		{"reschedule a system job", structs.JobTypeSystem, "/stop", []string{"-reschedule", "-batch-size", "3"}},
		{"in place", structs.JobTypeService, "/restart", []string{"-batch-size", "3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			const count = 6
			done := 0
			c := newRestartCluster(t, 0, tc.jobType, count, func(c *restartCluster, w http.ResponseWriter, r *http.Request) bool {
				c.lock.Lock()
				first := c.requests[r.Method+" "+r.URL.Path] == 1
				if !first && strings.HasSuffix(r.URL.Path, tc.end) {
					done++
				}
				c.lock.Unlock()
				if !first {
					return inPlace(c, w, r)
				}
				http.Error(w, "Your IP is issuing too many concurrent connections, please rate limit your calls", http.StatusTooManyRequests)
				return true
			})
			code, stderr := c.restart(tc.args...)
			must.Zero(t, code, must.Sprint(stderr))
			must.StrContains(t, stderr, "429")
			c.lock.Lock()
			defer c.lock.Unlock()
			must.Eq(t, count, done)
		})
	}
}

// The agent has fewer connections for the command than that wants, so it really refuses some: it
// closes the connection after its answer, and does not read the request.
func TestJobRestartCommand_Run_lowLimit(t *testing.T) {
	ci.Parallel(t)
	c := newRestartCluster(t, 12, structs.JobTypeService, 40, nil)
	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: &cli.ConcurrentUi{Ui: ui}}, refusedPause: 50 * time.Millisecond}
	code := cmd.Run([]string{"-address", c.srv.HTTPAddr(), "-yes", "-reschedule", "-batch-size", "40", "test"})
	must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.ErrorWriter.String(), "429")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRefusedTransport(t *testing.T) {
	ci.Parallel(t)
	type answers []func(*http.Request) (*http.Response, error) // the last one again and again
	answer := func(status int, header ...string) func(*http.Request) (*http.Response, error) {
		return func(*http.Request) (*http.Response, error) {
			resp := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("text"))}
			if len(header) > 0 {
				resp.Header.Set("Retry-After", header[0])
			}
			return resp, nil
		}
	}
	fail := func(sent string) func(*http.Request) (*http.Response, error) {
		return func(req *http.Request) (*http.Response, error) {
			client, server := net.Pipe()
			defer client.Close()
			go func() { _, _ = io.Copy(io.Discard, server) }()
			conn := &countedConn{Conn: client}
			_, _ = io.WriteString(conn, "an earlier request")
			httptrace.ContextClientTrace(req.Context()).GotConn(httptrace.GotConnInfo{Conn: conn})
			_, _ = io.WriteString(conn, sent)
			return nil, fmt.Errorf("read: %w", io.EOF)
		}
	}
	ok, refused, closed, closedEarly := answer(200), answer(429), fail("GET"), fail("")
	noAgent := func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }
	for _, tc := range []struct {
		name      string
		path      string
		answers   answers
		tries     int // 0 is not looked at
		status    int // 0 is an error
		from, to  time.Duration
		mustBeEOF bool
	}{
		{name: "an answer", answers: answers{ok}, tries: 1, status: 200},
		{name: "another error status", answers: answers{answer(500)}, tries: 1, status: 500},
		{name: "refused twice", answers: answers{refused, refused, ok}, tries: 3, status: 200, from: 2 * time.Second, to: 4 * time.Second},
		{name: "the agent says when", answers: answers{answer(429, "20"), ok}, tries: 2, status: 200, from: 20 * time.Second, to: 20 * time.Second},
		{name: "much later is too late", answers: answers{answer(429, "86400"), ok}, tries: 2, status: 200, from: time.Minute, to: time.Minute},
		{name: "refused for good", answers: answers{refused}, status: 429, from: 4 * time.Minute, to: 5*time.Minute + 2*time.Second},
		{name: "closed without an answer", answers: answers{closed, closed, ok}, tries: 3, status: 200, from: 2 * time.Second, to: 4 * time.Second},
		{name: "closed, then refused for longer", answers: answers{closed, refused, refused, refused, refused, refused, refused, refused, refused,
			refused, refused, refused, ok}, tries: 13, status: 200, from: 12 * time.Second, to: 24 * time.Second},
		{name: "closed for good", answers: answers{closed}, from: 27 * time.Second, to: 32 * time.Second, mustBeEOF: true},
		{name: "a restart in place that may be done", path: "/v1/client/allocation/a/restart", answers: answers{closed, ok}, tries: 1, mustBeEOF: true},
		{name: "a restart in place that was not sent", path: "/v1/client/allocation/a/restart", answers: answers{closedEarly, ok}, tries: 2, status: 200, from: time.Second, to: 2 * time.Second},
		{name: "a refused restart in place", path: "/v1/client/allocation/a/restart", answers: answers{refused, ok}, tries: 2, status: 200, from: time.Second, to: 2 * time.Second},
		{name: "nobody listens", answers: answers{noAgent, ok}, tries: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tries, told := 0, 0
				transport := newRefusedTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(req.Body)
					must.NoError(t, err)
					must.Eq(t, "body", string(body))
					answer := tc.answers[min(tries, len(tc.answers)-1)]
					tries++
					return answer(req)
				}), time.Second, func() { told++ })
				path := tc.path
				if path == "" {
					path = "/v1/allocation/a/stop"
				}
				req, err := http.NewRequest(http.MethodPut, "http://agent.test"+path, strings.NewReader("body"))
				must.NoError(t, err)
				start := time.Now()
				resp, err := transport.RoundTrip(req)
				if tc.status == 0 {
					must.Error(t, err)
				} else {
					must.NoError(t, err)
					must.Eq(t, tc.status, resp.StatusCode)
				}
				must.Eq(t, tc.mustBeEOF, errors.Is(err, io.EOF))
				if tc.tries > 0 {
					must.Eq(t, tc.tries, tries)
				}
				must.Between(t, tc.from, time.Since(start), tc.to)
				must.LessEq(t, 6, told, must.Sprint("the user is told once a minute"))
			})
		})
	}

	t.Run("the request is canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		transport := newRefusedTransport(roundTripFunc(refused), time.Minute, cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent.test/v1/jobs", nil)
		must.NoError(t, err)
		_, err = transport.RoundTrip(req)
		must.ErrorIs(t, err, context.Canceled)
	})
}

// Other programs hold all connections of the address for some seconds. The agent has only so many
// answers for refused requests, and it closes a connection without one after that. So a large
// batch in place asks slowly enough that each request gets its answer.
func TestJobRestartCommand_newClient_busyAgent(t *testing.T) {
	ci.Parallel(t)
	const limit = 60
	srv, _, url := testServer(t, false, func(c *agent.Config) { c.Limits.HTTPMaxConnsPerClient = pointer.Of(limit) })
	busy := make([]net.Conn, limit)
	for i := range busy {
		var err error
		busy[i], err = net.Dial("tcp", srv.Server.Addr)
		must.NoError(t, err)
		defer busy[i].Close()
	}

	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: &cli.ConcurrentUi{Ui: ui}, flagAddress: url}, refusedPause: 200 * time.Millisecond}
	client, err := cmd.newClient()
	must.NoError(t, err)
	errs := make(chan error, 50)
	for range cap(errs) {
		go func() {
			errs <- client.Allocations().Restart(&api.Allocation{ID: "8ba85cef-26a1-4f0c-a9d0-1d5c0d0f0a01"}, "", nil)
		}()
	}
	time.Sleep(2 * time.Second)
	for _, conn := range busy {
		_ = conn.Close()
	}
	for range cap(errs) {
		must.ErrorContains(t, <-errs, "Unknown allocation", must.Sprint("the answer of the agent to the request"))
	}
	must.StrContains(t, ui.ErrorWriter.String(), "429")
}

// Some commands behind one address restart large batches in place while the agent has no room for
// two minutes. All together they ask slower than the agent answers, and when it has room again
// they do not go on that slowly.
func TestRefusedTransport_turns(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		const commands, batch, busy = 5, 50, 2 * time.Minute
		start, answers := time.Now(), rate.NewLimiter(10, 100) // as in the agent
		agent := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			client, server := net.Pipe()
			defer client.Close()
			go func() { _, _ = io.Copy(io.Discard, server) }()
			conn := &countedConn{Conn: client}
			httptrace.ContextClientTrace(req.Context()).GotConn(httptrace.GotConnInfo{Conn: conn})
			_, _ = io.WriteString(conn, "the request")
			time.Sleep(10 * time.Millisecond)
			resp := &http.Response{StatusCode: 200, Body: http.NoBody}
			if time.Since(start) < busy {
				if !answers.Allow() {
					return nil, io.EOF
				}
				resp.StatusCode = http.StatusTooManyRequests
			}
			return resp, nil
		})
		type result struct {
			resp *http.Response
			err  error
		}
		results := make(chan result, commands*batch)
		for range commands {
			transport := newRefusedTransport(agent, time.Second, func() {})
			for range batch {
				go func() {
					req, err := http.NewRequest(http.MethodPut, "http://agent.test/v1/client/allocation/a/restart", nil)
					must.NoError(t, err)
					resp, err := transport.RoundTrip(req)
					results <- result{resp, err}
				}()
			}
		}
		for range cap(results) {
			r := <-results
			must.NoError(t, r.err)
			must.Eq(t, 200, r.resp.StatusCode)
		}
		must.Between(t, busy, time.Since(start), busy+15*time.Second)
	})
}

// A refused request is given up when the agent took none of the command for 5 minutes, and not
// because it waited for a connection of the command. But 30 minutes are the end in any case.
func TestRefusedTransport_patience(t *testing.T) {
	ci.Parallel(t)
	refuse := func() (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}, Body: http.NoBody}, nil
	}
	for _, tc := range []struct {
		name  string
		other time.Duration // how long there are other requests of the command
		lasts time.Duration // each of them
		wait  time.Duration // for a connection of the command, before the first answer
		busy  time.Duration // how long the agent refuses the request
		end   time.Duration // when the request is given up, 0 is never
	}{
		{"a long wait for a connection", 0, 0, 10 * time.Minute, 4 * time.Minute, 0},
		{"a long wait, and refused for good", 0, 0, 10 * time.Minute, time.Hour, 15 * time.Minute},
		{"another request is in progress", 20 * time.Minute, 20 * time.Minute, 0, 24 * time.Minute, 0},
		{"another request was in progress", 20 * time.Minute, 20 * time.Minute, 0, time.Hour, 25 * time.Minute},
		{"short requests are taken", 20 * time.Minute, time.Millisecond, 0, 23 * time.Minute, 0},
		{"another request never ends", 24 * time.Hour, 24 * time.Hour, 0, 23 * time.Hour, 30 * time.Minute},
		{"short requests are always taken", 24 * time.Hour, time.Millisecond, 10 * time.Minute, 23 * time.Hour, 40 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, tries := time.Now(), 0
				transport := newRefusedTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
					gotConn := httptrace.ContextClientTrace(req.Context()).GotConn
					if req.URL.Path == "/other" {
						gotConn(httptrace.GotConnInfo{})
						time.Sleep(tc.lasts)
						return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
					}
					if tries++; tries == 1 {
						time.Sleep(tc.wait)
					}
					gotConn(httptrace.GotConnInfo{})
					if time.Since(start) < tc.wait+tc.busy {
						return refuse()
					}
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				}), time.Second, func() {})
				send := func(path string) *http.Response {
					req, err := http.NewRequest(http.MethodPut, "http://agent.test"+path, nil)
					must.NoError(t, err)
					resp, err := transport.RoundTrip(req)
					must.NoError(t, err)
					return resp
				}
				var others sync.WaitGroup
				defer others.Wait() // the clock stops with the test
				others.Go(func() {
					for time.Since(start) < tc.other {
						send("/other")
						time.Sleep(time.Minute)
					}
				})
				status := send("/v1/client/allocation/a/restart").StatusCode
				if tc.end == 0 {
					must.Eq(t, 200, status)
					return
				}
				must.Eq(t, 429, status)
				must.Between(t, tc.end-time.Minute, time.Since(start), tc.end+time.Minute)
			})
		})
	}
}

// An agent can refuse a connection before the request is there, with 429 or by closing it. Go's
// client then has an error and no answer. Nothing of the request was sent, so each request is
// repeated, also a restart in place, and the agent gets it once.
func TestJobRestartCommand_newClient_refusedBeforeRequest(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct{ name, method, path, early string }{
		{"a query", http.MethodGet, "/v1/allocation/a", "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"},
		{"a stop", http.MethodPut, "/v1/allocation/a/stop", "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"},
		{"a restart in place", http.MethodPut, "/v1/client/allocation/a/restart", "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"},
		{"a restart in place, closed", http.MethodPut, "/v1/client/allocation/a/restart", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			must.NoError(t, err)
			defer listener.Close()

			const refusals = 2
			gaveUp, requests := make(chan struct{}, refusals), make(chan string, 10)
			go func() {
				for i := 0; ; i++ {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					if i < refusals {
						_, _ = io.WriteString(conn, tc.early)
						_ = conn.(*net.TCPConn).CloseWrite()
						_, _ = io.Copy(io.Discard, conn) // until the client closes it
						_ = conn.Close()
						gaveUp <- struct{}{}
						continue
					}
					if req, err := http.ReadRequest(bufio.NewReader(conn)); err == nil {
						requests <- req.Method + " " + req.URL.Path
						_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
					}
					_ = conn.Close()
				}
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			conns := 0
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
				// The request goes on when the client has met what came too early
				if conns++; conns <= refusals {
					<-gaveUp
				}
			}})
			cmd := &JobRestartCommand{Meta: Meta{Ui: cli.NewMockUi(), flagAddress: "http://" + listener.Addr().String()},
				refusedPause: 10 * time.Millisecond}
			client, err := cmd.newClient()
			must.NoError(t, err)
			var out map[string]any
			if tc.method == http.MethodGet {
				_, err = client.Raw().Query(tc.path, &out, (&api.QueryOptions{}).WithContext(ctx))
			} else {
				_, err = client.Raw().Write(tc.path, map[string]string{"a": "b"}, &out, (&api.WriteOptions{}).WithContext(ctx))
			}
			must.NoError(t, err)
			must.Eq(t, refusals+1, conns)
			must.Eq(t, tc.method+" "+tc.path, <-requests)
			must.Eq(t, 0, len(requests))
		})
	}
}

// All that wait share one request, and each gets an answer that is newer than what it knows.
func TestEvaluationWatch(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		var lock sync.Mutex
		index, running, most, changed := uint64(10), 0, 0, make(chan struct{})
		var failure error
		get := func(after uint64) ([]*api.Evaluation, *api.QueryMeta, error) {
			lock.Lock()
			defer lock.Unlock()
			running++
			most = max(most, running)
			for index <= after && failure == nil {
				wake := changed
				lock.Unlock()
				<-wake
				lock.Lock()
			}
			running--
			return []*api.Evaluation{{ID: fmt.Sprint(index)}}, &api.QueryMeta{LastIndex: index}, failure
		}
		change := func(to uint64, err error) {
			lock.Lock()
			index, failure = to, err
			close(changed)
			changed = make(chan struct{})
			lock.Unlock()
		}
		var watch evaluationWatch
		type result struct {
			after, index uint64
			err          error
		}
		results := make(chan result, 100)
		ask := func(ctx context.Context, after uint64) {
			go func() {
				evals, qm, err := watch.after(ctx, after, get)
				r := result{after: after, err: err}
				if err == nil {
					must.Eq(t, fmt.Sprint(qm.LastIndex), evals[0].ID)
					r.index = qm.LastIndex
				}
				results <- r
			}()
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		for _, after := range []uint64{15, 5, 10, 12, 1} {
			ask(ctx, after)
		}
		synctest.Wait()
		must.Eq(t, 2, len(results)) // 5 and 1
		for range 2 {
			r := <-results
			must.Less(t, 10, r.after)
			must.Eq(t, 10, r.index)
		}

		change(12, nil)
		synctest.Wait()
		must.Eq(t, 1, len(results))
		must.Eq(t, result{after: 10, index: 12}, <-results)

		leaves, leave := context.WithCancel(ctx)
		ask(leaves, 12)
		synctest.Wait()
		leave()
		must.ErrorIs(t, (<-results).err, context.Canceled)

		change(20, nil)
		must.Eq(t, 20, (<-results).index) // 15 and 12
		must.Eq(t, 20, (<-results).index)

		ask(ctx, 20)
		ask(ctx, 25)
		synctest.Wait()
		failed := errors.New("no leader")
		change(20, failed)
		must.ErrorIs(t, (<-results).err, failed)
		must.ErrorIs(t, (<-results).err, failed)

		change(30, nil) // and the next one asks again
		ask(ctx, 20)
		must.Eq(t, 30, (<-results).index)
		must.Eq(t, 1, most)
	})
}

// The answer to a wait that is over has no higher index, and that of a server whose state was
// restored has a lower one. Neither may leave somebody waiting.
func TestEvaluationWatch_sameIndex(t *testing.T) {
	ci.Parallel(t)
	for _, second := range []uint64{10, 3} {
		var watch evaluationWatch
		answers := []uint64{10, second}
		get := func(uint64) ([]*api.Evaluation, *api.QueryMeta, error) {
			answer := answers[0]
			answers = answers[1:]
			return nil, &api.QueryMeta{LastIndex: answer}, nil
		}
		_, qm, err := watch.after(context.Background(), 50, get)
		must.NoError(t, err)
		must.Eq(t, second, qm.LastIndex)
		must.SliceEmpty(t, answers)
	}
}

func TestNewAllocWaits(t *testing.T) {
	ci.Parallel(t)
	for requests, wait := range map[int]time.Duration{1: 0, 8: 0, 16: time.Second, 40: 400 * time.Millisecond, 10000: 100 * time.Millisecond} {
		w := newAllocWaits(requests)
		must.Eq(t, wait, w.wait, must.Sprint(requests))
		must.Eq(t, 8, cap(w.slots))
	}
}

// While nothing changes for a long time, a large batch asks less often.
func TestAllocWaits_quiet(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		w := newAllocWaits(40)
		for _, tc := range []struct {
			after   time.Duration
			changed bool
			wait    time.Duration
		}{
			{0, false, 400 * time.Millisecond},
			{119 * time.Second, false, 400 * time.Millisecond},
			{time.Second, false, 800 * time.Millisecond},
			{time.Hour, false, 2 * time.Second},
			{0, true, 400 * time.Millisecond},
		} {
			time.Sleep(tc.after)
			if tc.changed {
				w.changed.Store(time.Now().UnixNano())
			}
			must.Eq(t, tc.wait, w.waitTime())
		}
	})
}
