// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	mockdriver "github.com/bacanoo-io/norca/norca/drivers/mock"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/catalog"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/loader"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

const echoDriverName = "echo_vm"

func init() {
	catalog.Register(loader.PluginID{Name: echoDriverName, PluginType: base.PluginTypeDriver},
		&loader.InternalPluginConfig{Factory: func(ctx context.Context, logger hclog.Logger) any {
			return echoDriver{mockdriver.NewMockDriver(ctx, logger)}
		}})
}

// echoDriver has the tasks of the mock driver as VMs. What is written to the console comes back.
type echoDriver struct{ drivers.DriverPlugin }

type echoConsole struct {
	io.Reader
	*io.PipeWriter
}

func (echoConsole) Done() <-chan struct{} { return nil }

func (echoConsole) Err() error { return nil }

func (d echoDriver) PluginInfo() (*base.PluginInfoResponse, error) {
	info, err := d.DriverPlugin.PluginInfo()
	if err != nil {
		return nil, err
	}
	named := *info
	named.Name = echoDriverName
	return &named, nil
}

func (echoDriver) Capabilities() (*drivers.Capabilities, error) {
	return &drivers.Capabilities{SendSignals: true, FSIsolation: drivers.FSIsolationImage}, nil
}

func (echoDriver) OpenConsole(_ context.Context, _ string, takeOver bool) (drivers.Console, error) {
	if !takeOver {
		return nil, drivers.ErrConsoleInUse
	}
	r, w := io.Pipe()
	return echoConsole{io.MultiReader(strings.NewReader("login: "), r), w}, nil
}

// lineReader gives one text after the other and then waits.
type lineReader struct{ lines chan string }

func (r lineReader) Read(p []byte) (int, error) { return copy(p, <-r.lines), nil }

// The console from the API over the agent to the driver and back.
func TestVMConsole_HTTP(t *testing.T) {
	ci.Parallel(t)
	httpACLTest(t, func(c *Config) { c.LogLevel = "ERROR" }, func(s *TestAgent) {
		alloc := mockFSAlloc(s.client.NodeID(), map[string]any{"run_for": "10m"})
		alloc.Job.TaskGroups[0].Tasks[0].Driver = echoDriverName
		addAllocToClient(s, alloc, runningClientAlloc)
		token := func(index uint64, name, capability string) string {
			return mock.CreatePolicyAndToken(t, s.Agent.server.State(), index, name,
				mock.NamespacePolicy(alloc.Namespace, "read", []string{capability})).SecretID
		}
		right := token(1100, "console", acl.NamespaceCapabilityVMConsole)
		exec := token(1200, "exec", acl.NamespaceCapabilityAllocExec)

		client, err := api.NewClient(&api.Config{Address: "http://" + s.Server.Addr})
		must.NoError(t, err)
		target := &api.Allocation{ID: alloc.ID, NodeID: alloc.NodeID}
		open := func(ctx context.Context, task, token string, takeOver bool, in io.Reader, out io.Writer) error {
			client.SetSecretID(token)
			return client.Allocations().Console(ctx, target, task, takeOver, in, out, nil)
		}
		must.EqError(t, open(t.Context(), "web", right, false, nil, nil), "the console is in use")
		must.EqError(t, open(t.Context(), "web", exec, true, nil, nil), "Permission denied")
		must.EqError(t, open(t.Context(), "db", right, true, nil, nil), `unknown task name "db"`)

		// A browser sends the token in the first message
		for secret, want := range map[string]string{right: "the console is in use", exec: "Permission denied"} {
			conn, _, err := websocket.DefaultDialer.Dial("ws://"+s.Server.Addr+"/v1/client/allocation/"+alloc.ID+
				"/console?task=web&ws_handshake=true", nil)
			must.NoError(t, err)
			defer conn.Close()
			must.NoError(t, conn.WriteJSON(wsHandshakeMessage{Version: 1, AuthToken: secret}))
			must.StrContains(t, mustWsCloseFrame(t, conn).Text, want)
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		in, out := lineReader{make(chan string, 1)}, new(lockedBuffer)
		ended := make(chan error, 1)
		go func() { ended <- open(ctx, "web", right, true, in, out) }()
		mustShow := func(want string) {
			t.Helper()
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return out.text() == want }),
				wait.Timeout(20*time.Second), wait.Gap(10*time.Millisecond)))
		}
		mustShow("login: ")
		in.lines <- "root\r"
		mustShow("login: root\r")
		cancel()
		must.ErrorIs(t, <-ended, context.Canceled)
	})
}

// When a console has ended, its connection does not wait for a user who takes nothing. An exec
// session waits: its user can be somebody who reads page by page.
func TestStreamToWs_End(t *testing.T) {
	ci.Parallel(t)
	const frameLimit = 1000
	for _, tc := range []struct {
		name   string
		limits wsLimits
		send   int // the size of a message of the user
	}{
		{"console", wsLimits{end: 100 * time.Millisecond}, 0},
		{"console, message over the limit", wsLimits{end: 100 * time.Millisecond}, 2 * frameLimit},
		// A server between the agent and the node does not pass on that the node has cut the connection
		{"console, the stream does not end", wsLimits{message: time.Second, end: 100 * time.Millisecond}, 0},
		{"exec", wsLimits{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			var sent int                 // the messages, until the user takes no more
			stuck := make(chan struct{}) // closed then
			stream := func(conn io.ReadWriteCloser) {
				defer conn.Close()
				must.NoError(t, codec.NewDecoder(conn, structs.MsgpackHandle).Decode(new(cstructs.AllocConsoleRequest)))
				encoder := codec.NewEncoder(conn, structs.MsgpackHandle)
				payload := bytes.Repeat([]byte("x"), 64*1024)
				for {
					must.NoError(t, conn.(net.Conn).SetWriteDeadline(time.Now().Add(500*time.Millisecond)))
					if encoder.Encode(cstructs.StreamErrWrapper{Payload: payload}) != nil {
						close(stuck)
						if tc.send > 0 || tc.limits.message > 0 { // it ends when the pipe is closed
							must.NoError(t, conn.(net.Conn).SetWriteDeadline(time.Time{}))
							_, _ = conn.Write(payload)
						}
						return
					}
					sent++
				}
			}
			ended := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(ended)
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				ws.SetReadLimit(frameLimit)
				s := &HTTPServer{logger: testlog.HCLogger(t)}
				_, _ = s.streamToWs(ws, stream, "test", &cstructs.AllocConsoleRequest{}, tc.limits)
			}))
			defer srv.Close()
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			must.NoError(t, err)
			defer conn.Close()
			<-stuck
			if tc.send > 0 {
				must.NoError(t, conn.WriteMessage(websocket.TextMessage, bytes.Repeat([]byte(" "), tc.send)))
			}

			if tc.limits != (wsLimits{}) {
				select {
				case <-ended:
				case <-time.After(10 * time.Second):
					t.Error("the connection is still there")
				}
				return
			}
			time.Sleep(time.Second)
			got := 0
			for ; err == nil; got++ {
				_, _, err = conn.ReadMessage()
			}
			must.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), must.Sprint(err))
			<-ended
			must.Eq(t, sent, got-1)
		})
	}
}

// A user who is far behind still reads why the session has ended. What he sends meanwhile must not
// break the connection before.
func TestStreamToWs_Reason(t *testing.T) {
	ci.Parallel(t)
	const messages = 10 // the network takes them all
	stream := func(conn io.ReadWriteCloser) {
		defer conn.Close()
		must.NoError(t, codec.NewDecoder(conn, structs.MsgpackHandle).Decode(new(cstructs.AllocConsoleRequest)))
		encoder := codec.NewEncoder(conn, structs.MsgpackHandle)
		for i := range messages {
			if i == messages-1 {
				time.Sleep(300 * time.Millisecond) // a VM that is silent for a while
			}
			_ = encoder.Encode(cstructs.StreamErrWrapper{Payload: bytes.Repeat([]byte("x"), 4096)})
		}
		_ = encoder.Encode(cstructs.StreamErrWrapper{Error: cstructs.NewRpcError(drivers.ErrConsoleTaken, nil)})
	}
	refuse := func(conn io.ReadWriteCloser) {
		defer conn.Close()
		must.NoError(t, codec.NewDecoder(conn, structs.MsgpackHandle).Decode(new(cstructs.AllocConsoleRequest)))
		_ = codec.NewEncoder(conn, structs.MsgpackHandle).Encode(
			cstructs.StreamErrWrapper{Error: cstructs.NewRpcError(structs.ErrPermissionDenied, nil)})
	}
	startWith := func(t *testing.T, stream structs.StreamingRpcHandler, limits wsLimits) (*websocket.Conn, <-chan struct{}) {
		ended := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(ended)
			ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = (&HTTPServer{logger: testlog.HCLogger(t)}).streamToWs(ws, stream, "test", &cstructs.AllocConsoleRequest{}, limits)
		}))
		t.Cleanup(srv.Close)
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		must.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
		return conn, ended
	}
	start := func(t *testing.T, limits wsLimits) (*websocket.Conn, <-chan struct{}) {
		return startWith(t, stream, limits)
	}
	// signs sends what the client of the API sends all the time, for as long as that works.
	signs := func(conn *websocket.Conn) {
		for conn.WriteMessage(websocket.TextMessage, []byte("{}")) == nil {
			time.Sleep(20 * time.Millisecond)
		}
	}
	mustEnd := func(t *testing.T, ended <-chan struct{}) {
		t.Helper()
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Fatal("the connection is still there")
		}
	}

	t.Run("far behind", func(t *testing.T) {
		ci.Parallel(t)
		conn, ended := start(t, wsLimits{end: 500 * time.Millisecond, leave: 20 * time.Second, refused: time.Millisecond})
		go signs(conn)
		time.Sleep(2 * time.Second)
		got := 0
		var err error
		for ; err == nil; got++ {
			_, _, err = conn.ReadMessage()
		}
		must.ErrorContains(t, err, drivers.ErrConsoleTaken.Error())
		must.Eq(t, messages, got-1)
		mustEnd(t, ended)
	})
	t.Run("gives no sign", func(t *testing.T) {
		ci.Parallel(t)
		_, ended := start(t, wsLimits{end: 200 * time.Millisecond, leave: time.Minute})
		mustEnd(t, ended)
	})
	t.Run("gives no more signs", func(t *testing.T) {
		ci.Parallel(t)
		conn, ended := start(t, wsLimits{end: time.Second, leave: time.Minute})
		time.Sleep(500 * time.Millisecond) // the last message is out
		must.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("{}")))
		mustEnd(t, ended)
	})
	t.Run("silent for longer than the limit of a message", func(t *testing.T) {
		ci.Parallel(t)
		conn, _ := start(t, wsLimits{message: 100 * time.Millisecond, end: 10 * time.Second, leave: 10 * time.Second})
		got := 0
		var err error
		for ; err == nil; got++ {
			_, _, err = conn.ReadMessage()
		}
		must.ErrorContains(t, err, drivers.ErrConsoleTaken.Error())
		must.Eq(t, messages, got-1)
	})
	// It needs no right to be refused, so this must not hold a connection for long
	t.Run("refused, and never leaves", func(t *testing.T) {
		ci.Parallel(t)
		conn, ended := startWith(t, refuse, wsLimits{end: time.Minute, leave: time.Minute, refused: time.Second})
		conn.SetCloseHandler(func(int, string) error { return nil }) // no answer, which would be the end
		go signs(conn)
		_, _, err := conn.ReadMessage()
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
		mustEnd(t, ended)
	})
	t.Run("never leaves", func(t *testing.T) {
		ci.Parallel(t)
		conn, ended := start(t, wsLimits{end: 200 * time.Millisecond, leave: time.Second})
		go signs(conn)
		mustEnd(t, ended)
	})
}

// What is wrong is answered before the connection is one, and a task without a console in it.
func TestVMConsole_Refused(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, func(c *Config) { c.LogLevel = "ERROR" }, func(s *TestAgent) {
		alloc := mockFSAlloc(s.client.NodeID(), map[string]any{"run_for": "10m"})
		addAllocToClient(s, alloc, runningClientAlloc)
		path := "/v1/client/allocation/" + alloc.ID + "/console?task=web"

		req := httptest.NewRequest(http.MethodGet, path+"&take_over=perhaps", nil)
		_, err := s.Server.ClientAllocRequest(httptest.NewRecorder(), req)
		must.ErrorContains(t, err, "take_over value is not a boolean")
		must.Eq(t, http.StatusBadRequest, err.(HTTPCodedError).Code())

		conn, _, err := websocket.DefaultDialer.Dial("ws://"+s.Server.Addr+path, nil)
		must.NoError(t, err)
		defer conn.Close()
		end := mustWsCloseFrame(t, conn)
		must.Eq(t, websocket.ClosePolicyViolation, end.Code)
		must.StrContains(t, end.Text, "only a VM has a console")
		mustWsConnClosed(t, conn)
	})
}

func (b *lockedBuffer) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
