// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	mockdriver "github.com/bacanoo-io/norca/norca/drivers/mock"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/catalog"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/loader"
	"github.com/bacanoo-io/norca/norca/norca/mock"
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

func (echoDriver) OpenConsole(_ context.Context, _ string, takeOver bool) (io.ReadWriteCloser, error) {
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
