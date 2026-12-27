// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package checks

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/useragent"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"golang.org/x/exp/maps"
	"oss.indeed.com/go/libtime/libtimetest"
)

func splitURL(u string) (string, string) {
	// get the address and port for http server
	tokens := strings.Split(u, ":")
	addr, port := strings.TrimPrefix(tokens[1], "//"), tokens[2]
	return addr, port
}

func TestChecker_Do_HTTP(t *testing.T) {
	ci.Parallel(t)

	// an example response that will be truncated
	tooLong, truncate := bigResponse()

	// create an http server with various responses
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// handle query param requests with string match because we want to
		// test the path is set correctly instead of with escaped query params.
		if strings.Contains(r.URL.Path, "query-param") {
			if r.URL.RawQuery == "" {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, "400 bad request")
			} else {
				w.WriteHeader(200)
				_, _ = io.WriteString(w, "200 ok")
			}
			return
		}

		switch r.URL.Path {
		case "/fail":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "500 problem")
		case "/hang":
			time.Sleep(1 * time.Second)
			_, _ = io.WriteString(w, "too slow")
		case "/long-fail":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, tooLong)
		case "/long-not-fail":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, tooLong)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "200 ok")
		}
	}))
	defer ts.Close()

	// get the address and port for http server
	addr, port := splitURL(ts.URL)

	// create a mock clock so we can assert time is set
	now := time.Date(2022, 1, 2, 3, 4, 5, 6, time.UTC)
	clock := libtimetest.NewClockMock(t).NowMock.Return(now)

	makeQueryContext := func() *QueryContext {
		return &QueryContext{
			ID:               "abc123",
			CustomAddress:    addr,
			HostNetwork:      true,
			ServicePortLabel: port,
			Networks:         nil,
			NetworkStatus:    mock.NewNetworkStatus(addr),
			Ports:            nil,
			Group:            "group",
			Task:             "task",
			Service:          "service",
			Check:            "check",
		}
	}

	makeQuery := func(
		kind structs.CheckMode,
		path string,
	) *Query {
		return &Query{
			Mode:        kind,
			Type:        "http",
			Timeout:     100 * time.Millisecond,
			AddressMode: "auto",
			PortLabel:   port,
			Protocol:    "http",
			Path:        path,
			Method:      "GET",
		}
	}

	makeExpResult := func(
		kind structs.CheckMode,
		status structs.CheckStatus,
		code int,
		output string,
	) *structs.CheckQueryResult {
		return &structs.CheckQueryResult{
			ID:         "abc123",
			Mode:       kind,
			Status:     status,
			StatusCode: code,
			Output:     output,
			Timestamp:  now.Unix(),
			Group:      "group",
			Task:       "task",
			Service:    "service",
			Check:      "check",
		}
	}

	cases := []struct {
		name      string
		qc        *QueryContext
		q         *Query
		expResult *structs.CheckQueryResult
	}{{
		name: "200 healthiness",
		qc:   makeQueryContext(),
		q:    makeQuery(structs.Healthiness, "/"),
		expResult: makeExpResult(
			structs.Healthiness,
			structs.CheckSuccess,
			http.StatusOK,
			"nomad: http ok",
		),
	}, {
		name: "200 readiness",
		qc:   makeQueryContext(),
		q:    makeQuery(structs.Readiness, "/"),
		expResult: makeExpResult(
			structs.Readiness,
			structs.CheckSuccess,
			http.StatusOK,
			"nomad: http ok",
		),
	}, {
		name: "500 healthiness",
		qc:   makeQueryContext(),
		q:    makeQuery(structs.Healthiness, "fail"),
		expResult: makeExpResult(
			structs.Healthiness,
			structs.CheckFailure,
			http.StatusInternalServerError,
			"500 problem",
		),
	}, {
		name: "hang",
		qc:   makeQueryContext(),
		q:    makeQuery(structs.Healthiness, "hang"),
		expResult: makeExpResult(
			structs.Healthiness,
			structs.CheckFailure,
			0,
			fmt.Sprintf(`nomad: Get "%s/hang": context deadline exceeded`, ts.URL),
		),
	}, {
		name: "500 truncate",
		qc:   makeQueryContext(),
		q:    makeQuery(structs.Healthiness, "long-fail"),
		expResult: makeExpResult(
			structs.Healthiness,
			structs.CheckFailure,
			http.StatusInternalServerError,
			truncate,
		),
	}, {
		name: "201 truncate",
		qc:   makeQueryContext(),
		q:    makeQuery(structs.Healthiness, "long-not-fail"),
		expResult: makeExpResult(
			structs.Healthiness,
			structs.CheckSuccess,
			http.StatusCreated,
			truncate,
		),
	}, {
		name: "query param",
		qc:   makeQueryContext(),
		q:    makeQuery(structs.Healthiness, "query-param?a=b"),
		expResult: makeExpResult(
			structs.Healthiness,
			structs.CheckSuccess,
			http.StatusOK,
			"nomad: http ok",
		),
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := testlog.HCLogger(t)

			c := New(logger)
			c.(*checker).clock = clock

			ctx := context.Background()
			result := c.Do(ctx, tc.qc, tc.q)
			must.Eq(t, tc.expResult, result)
		})
	}
}

// bigResponse creates a response payload larger than the maximum outputSizeLimit
// as well as the same response but truncated to length of outputSizeLimit
func bigResponse() (string, string) {
	size := outputSizeLimit + 5
	b := make([]byte, size, size)
	for i := 0; i < size; i++ {
		b[i] = 'a'
	}
	s := string(b)
	return s, s[:outputSizeLimit]
}

func TestChecker_Do_HTTP_extras(t *testing.T) {
	ci.Parallel(t)

	// record the method, body, and headers of the request
	var (
		method  string
		body    []byte
		headers map[string][]string
		host    string
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		body, _ = io.ReadAll(r.Body)
		headers = maps.Clone(r.Header)
		host = r.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	// get the address and port for http server
	addr, port := splitURL(ts.URL)

	// make headers from key-value pairs
	makeHeaders := func(more ...[2]string) http.Header {
		h := make(http.Header)
		for _, extra := range more {
			h.Set(extra[0], extra[1])
		}
		return h
	}

	encoding := [2]string{"Accept-Encoding", "gzip"}
	agent := [2]string{useragent.Header, useragent.String()}

	cases := []struct {
		name    string
		method  string
		body    string
		headers http.Header
	}{
		{
			name:    "method GET",
			method:  "GET",
			headers: makeHeaders(encoding, agent),
		},
		{
			name:    "method Get",
			method:  "Get",
			headers: makeHeaders(encoding, agent),
		},
		{
			name:    "method HEAD",
			method:  "HEAD",
			headers: makeHeaders(agent),
		},
		{
			name:   "extra headers",
			method: "GET",
			headers: makeHeaders(encoding, agent,
				[2]string{"X-My-Header", "hello"},
				[2]string{"Authorization", "Basic ZWxhc3RpYzpjaGFuZ2VtZQ=="},
			),
		},
		{
			name:   "user agent header",
			method: "GET",
			headers: makeHeaders(encoding,
				[2]string{"User-Agent", "my-custom-agent"},
			),
		},
		{
			name:   "host header",
			method: "GET",
			headers: makeHeaders(encoding, agent,
				[2]string{"Host", "hello"},
				[2]string{"Test-Abc", "hello"},
			),
		},
		{
			name:   "host header without normalization",
			method: "GET",
			body:   "",
			// This is needed to prevent header normalization by http.Header.Set
			headers: func() map[string][]string {
				h := makeHeaders(encoding, agent, [2]string{"Test-Abc", "hello"})
				h["hoST"] = []string{"heLLO"}
				return h
			}(),
		},
		{
			name:    "with body",
			method:  "POST",
			headers: makeHeaders(encoding, agent),
			body:    "some payload",
		},
	}

	for _, tc := range cases {
		qc := &QueryContext{
			ID:               "abc123",
			CustomAddress:    addr,
			HostNetwork:      true,
			ServicePortLabel: port,
			Networks:         nil,
			NetworkStatus:    mock.NewNetworkStatus(addr),
			Ports:            nil,
			Group:            "group",
			Task:             "task",
			Service:          "service",
			Check:            "check",
		}

		q := &Query{
			Mode:        structs.Healthiness,
			Type:        "http",
			Timeout:     1 * time.Second,
			AddressMode: "auto",
			PortLabel:   port,
			Protocol:    "http",
			Path:        "/",
			Method:      tc.method,
			Headers:     tc.headers,
			Body:        tc.body,
		}

		t.Run(tc.name, func(t *testing.T) {
			logger := testlog.HCLogger(t)
			c := New(logger)
			ctx := context.Background()
			result := c.Do(ctx, qc, q)
			must.Eq(t, http.StatusOK, result.StatusCode,
				must.Sprintf("test.URL: %s", ts.URL),
				must.Sprintf("headers: %v", tc.headers),
				must.Sprintf("received headers: %v", tc.headers),
			)
			must.Eq(t, tc.method, method)
			must.Eq(t, tc.body, string(body))

			hostSent := false

			for key, values := range tc.headers {
				if strings.EqualFold(key, "Host") && len(values) > 0 {
					must.Eq(t, values[0], host)
					hostSent = true
					delete(tc.headers, key)

				}
			}
			if !hostSent {
				must.Nil(t, tc.headers["Host"])
			}

			must.Eq(t, tc.headers, headers)
		})
	}
}

func TestChecker_Do_TCP(t *testing.T) {
	ci.Parallel(t)

	// create a mock clock so we can assert time is set
	now := time.Date(2022, 1, 2, 3, 4, 5, 6, time.UTC)
	clock := libtimetest.NewClockMock(t).NowMock.Return(now)

	makeQueryContext := func(address string, port int) *QueryContext {
		return &QueryContext{
			ID:               "abc123",
			CustomAddress:    address,
			HostNetwork:      true,
			ServicePortLabel: fmt.Sprintf("%d", port),
			Networks:         nil,
			NetworkStatus:    mock.NewNetworkStatus(address),
			Ports:            nil,
			Group:            "group",
			Task:             "task",
			Service:          "service",
			Check:            "check",
		}
	}

	makeQuery := func(
		kind structs.CheckMode,
		port int,
	) *Query {
		return &Query{
			Mode:        kind,
			Type:        "tcp",
			Timeout:     100 * time.Millisecond,
			AddressMode: "auto",
			PortLabel:   fmt.Sprintf("%d", port),
		}
	}

	makeExpResult := func(
		kind structs.CheckMode,
		status structs.CheckStatus,
		output string,
	) *structs.CheckQueryResult {
		return &structs.CheckQueryResult{
			ID:        "abc123",
			Mode:      kind,
			Status:    status,
			Output:    output,
			Timestamp: now.Unix(),
			Group:     "group",
			Task:      "task",
			Service:   "service",
			Check:     "check",
		}
	}

	ports := ci.PortAllocator.Grab(3)

	cases := []struct {
		name      string
		qc        *QueryContext
		q         *Query
		tcpMode   string // "ok", "off", "hang"
		tcpPort   int
		expResult *structs.CheckQueryResult
	}{{
		name:    "tcp ok",
		qc:      makeQueryContext("localhost", ports[0]),
		q:       makeQuery(structs.Healthiness, ports[0]),
		tcpMode: "ok",
		tcpPort: ports[0],
		expResult: makeExpResult(
			structs.Healthiness,
			structs.CheckSuccess,
			"nomad: tcp ok",
		),
	}, {
		name:    "tcp not listening",
		qc:      makeQueryContext("127.0.0.1", ports[1]),
		q:       makeQuery(structs.Healthiness, ports[1]),
		tcpMode: "off",
		tcpPort: ports[1],
		expResult: makeExpResult(
			structs.Healthiness,
			structs.CheckFailure,
			fmt.Sprintf("dial tcp 127.0.0.1:%d: connect: connection refused", ports[1]),
		),
	}, {
		name:    "tcp slow accept",
		qc:      makeQueryContext("localhost", ports[2]),
		q:       makeQuery(structs.Healthiness, ports[2]),
		tcpMode: "hang",
		tcpPort: ports[2],
		expResult: makeExpResult(
			structs.Healthiness,
			structs.CheckFailure,
			"dial tcp: lookup localhost: i/o timeout",
		),
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := testlog.HCLogger(t)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			c := New(logger)
			c.(*checker).clock = clock

			switch tc.tcpMode {
			case "ok":
				// simulate tcp server by listening
				tcpServer(t, ctx, tc.tcpPort)
			case "hang":
				// simulate tcp hang by setting an already expired context
				timeout, stop := context.WithDeadline(ctx, now.Add(-1*time.Second))
				defer stop()
				ctx = timeout
			case "off":
				// simulate tcp dead connection by not listening
			}

			result := c.Do(ctx, tc.qc, tc.q)
			must.Eq(t, tc.expResult, result)
		})
	}
}

// tcpServer will start a tcp listener that accepts connections and closes them.
// The caller can close the listener by cancelling ctx.
func tcpServer(t *testing.T, ctx context.Context, port int) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", net.JoinHostPort(
		"localhost", fmt.Sprintf("%d", port),
	))
	must.NoError(t, err, must.Sprint("port", port))
	t.Cleanup(func() {
		_ = l.Close()
	})

	go func() {
		// caller can stop us by cancelling ctx
		for {
			_, acceptErr := l.Accept()
			if acceptErr != nil {
				return
			}
		}
	}()
}

func TestChecker_Do_HTTPS_TLSSkipVerify(t *testing.T) {
	ci.Parallel(t)

	// A service whose certificate no CA of the client knows, as one issued by
	// a private CA (Norca).
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	addr, port := splitURL(ts.URL)

	qc := &QueryContext{
		ID:               "abc123",
		CustomAddress:    addr,
		HostNetwork:      true,
		ServicePortLabel: port,
		NetworkStatus:    mock.NewNetworkStatus(addr),
	}
	query := func(skip bool) *Query {
		return &Query{
			Mode:          structs.Healthiness,
			Type:          "http",
			Timeout:       time.Second,
			AddressMode:   "auto",
			PortLabel:     port,
			Protocol:      "https",
			Path:          "/",
			Method:        "GET",
			TLSSkipVerify: skip,
		}
	}

	c := New(testlog.HCLogger(t))
	ctx := context.Background()

	// Verified: the certificate is refused.
	result := c.Do(ctx, qc, query(false))
	must.Eq(t, structs.CheckFailure, result.Status)
	must.StrContains(t, result.Output, "certificate")

	// tls_skip_verify: the check passes.
	result = c.Do(ctx, qc, query(true))
	must.Eq(t, structs.CheckSuccess, result.Status)

	// The verifying client is not changed by the other one.
	result = c.Do(ctx, qc, query(false))
	must.Eq(t, structs.CheckFailure, result.Status)
}

// A check of a type that the client does not know fails; it must not pass
// because its port is open.
func TestChecker_Do_UnknownType(t *testing.T) {
	ci.Parallel(t)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()
	addr, port := splitURL(ts.URL)

	for _, checkType := range []string{"HTTP", "grpc", ""} {
		t.Run(checkType, func(t *testing.T) {
			result := New(testlog.HCLogger(t)).Do(context.Background(), &QueryContext{
				ID:               "abc123",
				CustomAddress:    addr,
				ServicePortLabel: port,
				NetworkStatus:    mock.NewNetworkStatus(addr),
				Check:            "check",
			}, &Query{Mode: structs.Healthiness, Type: checkType, Timeout: 5 * time.Second})
			must.Eq(t, structs.CheckFailure, result.Status)
			must.StrContains(t, result.Output, fmt.Sprintf("%q", checkType))
			must.Eq(t, structs.CheckID("abc123"), result.ID)
			must.Eq(t, structs.Healthiness, result.Mode)
			must.Positive(t, result.Timestamp)
		})
	}
}

// A TCP check closes its connection. The test isn't parallel, as it turns the
// garbage collector off, which closes a lost connection too.
func TestChecker_Do_TCP_ClosesConnection(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	l, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	defer l.Close()

	result := New(testlog.HCLogger(t)).Do(context.Background(), ownContext(l.Addr().(*net.TCPAddr).Port),
		&Query{Type: structs.ServiceCheckTCP, Timeout: time.Second})
	must.Eq(t, structs.CheckSuccess, result.Status)

	conn, err := l.Accept()
	must.NoError(t, err)
	defer conn.Close()
	must.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Read(make([]byte, 1))
	must.ErrorIs(t, err, io.EOF)
}

// A check asks its service, whatever proxy the environment of the agent names.
func TestChecker_Do_HTTP_NoProxy(t *testing.T) {
	ci.Parallel(t)
	c := New(testlog.HCLogger(t)).(*checker)
	must.MapLen(t, 6, c.httpClients)
	for _, client := range c.httpClients {
		must.True(t, client.Transport.(*http.Transport).Proxy == nil)
	}
}

// answers starts a server for checks that answers with f, and returns the port
// it listens on and the number of its requests.
func answers(t *testing.T, secure bool, f http.HandlerFunc) (int, *atomic.Int32) {
	t.Helper()
	requests := new(atomic.Int32)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		f(w, r)
	}))
	if secure {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().(*net.TCPAddr).Port, requests
}

func ok(http.ResponseWriter, *http.Request) {}

// ownContext is that of a service at an address that the client has worked out
// itself, which is a loopback one on a node in development mode.
func ownContext(port int) *QueryContext {
	return &QueryContext{
		ServicePortLabel: "p",
		NetworkStatus:    mock.NewNetworkStatus("127.0.0.1"),
		Ports:            structs.AllocatedPorts{{Label: "p", Value: port, HostIP: "127.0.0.1"}},
	}
}

func httpQuery(path string) *Query {
	return &Query{Type: structs.ServiceCheckHTTP, Protocol: "http", Method: "GET", Path: path,
		Timeout: 5 * time.Second, TLSSkipVerify: true}
}

// A path that names another target after its interpolation fails the check, and
// the target is not asked.
func TestChecker_Do_HTTP_PathNamesTarget(t *testing.T) {
	ci.Parallel(t)
	service, _ := answers(t, false, ok)
	other, asked := answers(t, false, ok)
	c := New(testlog.HCLogger(t))

	for _, path := range []string{
		fmt.Sprintf("//127.0.0.1:%d/", other),
		fmt.Sprintf("http://127.0.0.1:%d/", other),
		fmt.Sprintf("//user@127.0.0.1:%d/", other),
		"mailto:x",
	} {
		result := c.Do(context.Background(), ownContext(service), httpQuery(path))
		must.Eq(t, structs.CheckFailure, result.Status, must.Sprint(path))
		must.StrContains(t, result.Output, "names a scheme or a host")
	}
	must.Zero(t, asked.Load())

	result := c.Do(context.Background(), ownContext(service), httpQuery("health?full=http://x/"))
	must.Eq(t, structs.CheckSuccess, result.Status)
}

// A redirect is followed within the service, and is the answer to the check if
// it leads elsewhere.
func TestChecker_Do_HTTP_Redirect(t *testing.T) {
	ci.Parallel(t)
	unhealthy := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }
	otherPort, askedPort := answers(t, false, unhealthy)
	securePort, askedSecure := answers(t, true, unhealthy)

	service, _ := answers(t, false, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/unhealthy":
			unhealthy(w, r)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			w.Header().Set("Location", r.URL.Query().Get("to"))
			w.WriteHeader(http.StatusFound)
		}
	})
	c := New(testlog.HCLogger(t))
	check := func(to string) *structs.CheckQueryResult {
		return c.Do(context.Background(), ownContext(service), httpQuery("/?to="+url.QueryEscape(to)))
	}

	for _, to := range []string{
		"/unhealthy",
		fmt.Sprintf("http://127.0.0.1:%d/unhealthy", service),
		fmt.Sprintf("https://127.0.0.1:%d/", securePort),
	} {
		result := check(to)
		must.Eq(t, http.StatusServiceUnavailable, result.StatusCode, must.Sprint("followed to ", to))
		must.Eq(t, structs.CheckFailure, result.Status)
	}
	must.Eq(t, 1, askedSecure.Load())

	for _, to := range []string{
		fmt.Sprintf("http://localhost:%d/unhealthy", service),
		fmt.Sprintf("https://localhost:%d/", securePort),
		fmt.Sprintf("http://127.0.0.1:%d/", otherPort),
		"http://127.0.0.1/",
		"https://login.example.com/",
	} {
		result := check(to)
		must.Eq(t, http.StatusFound, result.StatusCode, must.Sprint("not followed to ", to))
		must.Eq(t, structs.CheckSuccess, result.Status)
	}
	must.Zero(t, askedPort.Load())
	must.Eq(t, 1, askedSecure.Load())

	result := check("/loop")
	must.Eq(t, structs.CheckFailure, result.Status)
	must.StrContains(t, result.Output, "stopped after 10 redirects")
}

// The address that a job gives its service is checked where the client
// connects to it: it may come from an interpolation or a host name.
func TestChecker_Do_CustomAddress(t *testing.T) {
	ci.Parallel(t)
	c := New(testlog.HCLogger(t))
	port, asked := answers(t, false, ok)

	for _, kind := range []string{structs.ServiceCheckHTTP, structs.ServiceCheckTCP} {
		do := func(address string, hostNetwork bool) *structs.CheckQueryResult {
			query := httpQuery("/")
			query.Type = kind
			return c.Do(context.Background(), &QueryContext{
				CustomAddress:    address,
				HostNetwork:      hostNetwork,
				ServicePortLabel: strconv.Itoa(port),
				NetworkStatus:    mock.NewNetworkStatus("172.26.64.2"),
			}, query)
		}

		// The first ones leave open connections, which the others must not use.
		must.Eq(t, structs.CheckSuccess, c.Do(context.Background(), ownContext(port), httpQuery("/")).Status)
		for _, address := range []string{"127.0.0.1", "localhost"} {
			must.Eq(t, structs.CheckSuccess, do(address, true).Status, must.Sprint(kind, address))
		}
		before := asked.Load()
		for _, address := range []string{"127.0.0.1", "localhost", "::ffff:127.0.0.1", "0.0.0.0"} {
			result := do(address, false)
			must.Eq(t, structs.CheckFailure, result.Status, must.Sprint(kind, address))
			must.StrContains(t, result.Output, "is that of the host itself")
		}
		must.Eq(t, before, asked.Load())

		for _, address := range []string{"169.254.169.254", "::ffff:169.254.169.254"} {
			for _, hostNetwork := range []bool{true, false} {
				result := do(address, hostNetwork)
				must.Eq(t, structs.CheckFailure, result.Status)
				must.StrContains(t, result.Output, "is link-local")
			}
		}
	}
}
