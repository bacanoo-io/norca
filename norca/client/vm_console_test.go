// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	mockdriver "github.com/bacanoo-io/norca/norca/drivers/mock"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/loader"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dproto "github.com/bacanoo-io/norca/norca/plugins/drivers/proto"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// consoleDriver has the tasks of the mock driver as VMs with a console.
type consoleDriver struct {
	mu        sync.Mutex
	open      func(taskID string, takeOver bool) (drivers.Console, error)
	opened    int
	isolation drivers.FSIsolation // "" is that of a VM
}

func (d *consoleDriver) OpenConsole(_ context.Context, taskID string, takeOver bool) (drivers.Console, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.opened++
	return d.open(taskID, takeOver)
}

// consolePlugin is one instance of the driver.
type consolePlugin struct {
	drivers.DriverPlugin
	*consoleDriver
}

func (p consolePlugin) Capabilities() (*drivers.Capabilities, error) {
	return &drivers.Capabilities{SendSignals: true, FSIsolation: cmp.Or(p.isolation, drivers.FSIsolationImage)}, nil
}

// ExecTaskStreaming runs a command that writes what it reads, until its session ends.
func (p consolePlugin) ExecTaskStreaming(ctx context.Context, _ string, opts *drivers.ExecOptions) (*drivers.ExitResult, error) {
	_, _ = io.WriteString(opts.Stdout, "login: ")
	_, _ = io.Copy(opts.Stdout, opts.Stdin)
	return &drivers.ExitResult{ExitCode: 7}, ctx.Err()
}

func (d *consoleDriver) set(open func(taskID string, takeOver bool) (drivers.Console, error)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.open = open
}

func (d *consoleDriver) opens() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.opened
}

// plugins returns a loader with the driver as "mock_driver".
func (d *consoleDriver) plugins(t *testing.T) loader.PluginCatalog {
	catalog, err := loader.NewPluginLoader(&loader.PluginLoaderConfig{
		Logger: testlog.HCLogger(t), SupportedVersions: loader.AgentSupportedApiVersions,
		InternalPlugins: map[loader.PluginID]*loader.InternalPluginConfig{
			{Name: "mock_driver", PluginType: base.PluginTypeDriver}: {Factory: func(ctx context.Context, logger hclog.Logger) any {
				return consolePlugin{mockdriver.NewMockDriver(ctx, logger), d}
			}},
		},
	})
	must.NoError(t, err)
	return catalog
}

// consoleBench is a client of an ACL server, with a VM that runs.
type consoleBench struct {
	server *norca.Server
	client *Client
	driver *consoleDriver
	root   *structs.ACLToken
	alloc  *structs.Allocation
	task   string
	log    *lockedText
}

type lockedText struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lockedText) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *lockedText) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func newConsoleBench(t *testing.T, change func(*config.Config)) *consoleBench {
	return newConsoleBenchWith(t, &consoleDriver{}, change)
}

func newConsoleBenchWith(t *testing.T, driver *consoleDriver, change func(*config.Config)) *consoleBench {
	server, root, cleanup := norca.TestACLServer(t, nil)
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, server.RPC)

	b := &consoleBench{server: server, root: root, driver: driver, log: &lockedText{}}
	b.driver.set(func(string, bool) (drivers.Console, error) { return newTestConsole("login: "), nil })
	client, cleanupClient := TestClient(t, func(c *config.Config) {
		c.ACLEnabled = true
		c.Servers = []string{server.GetConfig().RPCAddr.String()}
		c.RPCHoldTimeout = time.Second
		c.PluginLoader = b.driver.plugins(t)
		c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{Level: hclog.Trace, Output: b.log, JSONFormat: true})
		if change != nil {
			change(c)
		}
	})
	t.Cleanup(func() { _ = cleanupClient() })
	b.client = client

	job := mock.BatchJob()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Tasks[0].Config = map[string]any{"run_for": "10m"}
	allocs := testutil.WaitForRunningWithToken(t, server.RPC, job, root.SecretID)
	must.Len(t, 1, allocs)
	alloc, err := server.State().AllocByID(nil, allocs[0].ID)
	must.NoError(t, err)
	b.alloc, b.task = alloc, job.TaskGroups[0].Tasks[0].Name
	return b
}

// token returns a token with one policy.
func (b *consoleBench) token(t *testing.T, name, rules string) *structs.ACLToken {
	index, err := b.server.State().LatestIndex()
	must.NoError(t, err)
	return mock.CreatePolicyAndToken(t, b.server.State(), index+1, name, rules)
}

func (b *consoleBench) request(token string) *cstructs.AllocConsoleRequest {
	return &cstructs.AllocConsoleRequest{AllocID: b.alloc.ID, Task: b.task, QueryOptions: structs.QueryOptions{
		Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token}}
}

// consoleUser is the other side of the stream.
type consoleUser struct {
	net.Conn
	t       *testing.T
	encoder *codec.Encoder
	decoder *codec.Decoder
	ended   chan struct{} // the handler has returned
}

func openConsole(t *testing.T, handler structs.StreamingRpcHandler, req any) *consoleUser {
	t.Helper()
	user, conn := net.Pipe()
	u := &consoleUser{Conn: user, t: t, ended: make(chan struct{}),
		encoder: codec.NewEncoder(user, structs.MsgpackHandle), decoder: codec.NewDecoder(user, structs.MsgpackHandle)}
	go func() {
		defer close(u.ended)
		handler(conn)
	}()
	t.Cleanup(func() { user.Close() })
	must.NoError(t, user.SetDeadline(time.Now().Add(20*time.Second)))
	must.NoError(t, u.encoder.Encode(req))
	return u
}

// next returns what the console sends next, or its error.
func (u *consoleUser) next() (string, *cstructs.RpcError) {
	u.t.Helper()
	var msg cstructs.StreamErrWrapper
	must.NoError(u.t, u.decoder.Decode(&msg))
	if msg.Error != nil {
		return "", msg.Error
	}
	var frame drivers.ExecTaskStreamingResponseMsg
	must.NoError(u.t, json.Unmarshal(msg.Payload, &frame))
	must.NotNil(u.t, frame.Stdout)
	return string(frame.Stdout.Data), nil
}

func (u *consoleUser) write(text string) {
	u.t.Helper()
	must.NoError(u.t, u.encoder.Encode(&drivers.ExecTaskStreamingRequestMsg{Stdin: &dproto.ExecTaskStreamingIOOperation{Data: []byte(text)}}))
}

func (u *consoleUser) mustBeRefused(code int64, text string) {
	u.t.Helper()
	_, err := u.next()
	must.NotNil(u.t, err)
	must.StrContains(u.t, err.Message, text)
	if code != 0 {
		must.NotNil(u.t, err.Code)
		must.Eq(u.t, code, *err.Code)
	}
}

// testConsole gives its text, and what is written comes back.
type testConsole struct {
	text   io.Reader
	rest   []string // what comes after an end with io.EOF
	left   atomic.Bool
	in     *io.PipeWriter
	closed chan struct{}
	once   sync.Once
	why    error       // set before closed is closed
	deaf   atomic.Bool // the guest takes no input
}

func newTestConsole(text string) *testConsole {
	r, w := io.Pipe()
	return &testConsole{text: io.MultiReader(strings.NewReader(text), r), in: w, closed: make(chan struct{})}
}

func (c *testConsole) Read(p []byte) (int, error) {
	if c.left.Load() {
		return 0, io.ErrClosedPipe
	}
	n, err := c.text.Read(p)
	if err == io.EOF && len(c.rest) > 0 {
		n, err = copy(p, c.rest[0]), nil
		if c.rest[0] = c.rest[0][n:]; c.rest[0] == "" {
			c.rest = c.rest[1:]
		}
	}
	return n, err
}

func (c *testConsole) Write(p []byte) (int, error) {
	if c.deaf.Load() {
		<-c.closed
		return 0, io.ErrClosedPipe
	}
	return c.in.Write(p)
}

func (c *testConsole) Done() <-chan struct{} { return c.closed }

func (c *testConsole) Err() error { return c.why }

func (c *testConsole) Close() error {
	c.left.Store(true)
	c.end(io.ErrClosedPipe)
	return nil
}

// end lets the reader get the error.
func (c *testConsole) end(err error) {
	c.once.Do(func() {
		c.why = err
		close(c.closed)
	})
	if err != nil {
		c.in.CloseWithError(err)
	}
}

func namespaceRules(namespace string, capabilities ...string) string {
	return mock.NamespacePolicy(namespace, "", capabilities)
}

// The console is a login at the machine. Only the right for it opens it, in the namespace of
// the allocation, and what holds for exec holds here too.
func TestConsole_Rights(t *testing.T) {
	ci.Parallel(t)
	b := newConsoleBench(t, nil)
	handler, err := b.client.StreamingRpcHandler("Allocations.Console")
	must.NoError(t, err)

	right := b.token(t, "console", namespaceRules("default", acl.NamespaceCapabilityVMConsole))
	other := b.token(t, "other", namespaceRules("other", acl.NamespaceCapabilityVMConsole))
	for name, token := range map[string]string{
		"write":           b.token(t, "write", mock.NamespacePolicy("default", acl.PolicyWrite, nil)).SecretID,
		"exec":            b.token(t, "exec", namespaceRules("default", acl.NamespaceCapabilityAllocExec, acl.NamespaceCapabilityAllocNodeExec)).SecretID,
		"other namespace": other.SecretID,
		"no token":        "",
		"unknown token":   uuid.Generate(),
	} {
		t.Run(name, func(t *testing.T) {
			for _, namespace := range []string{"default", "other"} { // that of the allocation counts
				req := b.request(token)
				req.Namespace = namespace
				openConsole(t, handler, req).mustBeRefused(0, structs.ErrPermissionDenied.Error())
			}
		})
	}
	must.Zero(t, b.driver.opens())

	mustOpen := func(t *testing.T, token string) {
		t.Helper()
		text, rpcErr := openConsole(t, handler, b.request(token)).next()
		must.Nil(t, rpcErr)
		must.Eq(t, "login: ", text)
	}
	mustOpen(t, right.SecretID)
	mustOpen(t, b.root.SecretID)

	// A policy that is bound to the job: a user at the console can use the rights of the task
	store := b.server.State()
	index, err := store.LatestIndex()
	must.NoError(t, err)
	bound := &structs.ACLPolicy{Name: "ops-policy", Rules: `namespace "default" { policy = "read" }`,
		JobACL: &structs.JobACL{Namespace: "default", JobID: b.alloc.JobID}}
	bound.SetHash()
	must.NoError(t, store.UpsertACLPolicies(structs.MsgTypeTestSetup, index+1, []*structs.ACLPolicy{bound}))
	holder := mock.CreateToken(t, store, index+2, []string{"console", "ops-policy"})
	openConsole(t, handler, b.request(right.SecretID)).mustBeRefused(403, `doesn't hold "ops-policy"`)
	mustOpen(t, holder.SecretID)
	mustOpen(t, b.root.SecretID)

	// Without the servers nobody can say which policies are bound
	must.NoError(t, b.server.Shutdown())
	openConsole(t, handler, b.request(holder.SecretID)).mustBeRefused(0, "the servers")

	// The node itself looks at the namespace of the allocation, before it asks them
	req := b.request(other.SecretID)
	req.Namespace = "other"
	openConsole(t, handler, req).mustBeRefused(0, structs.ErrPermissionDenied.Error())
}

func TestConsole_RemoteExecDisabled(t *testing.T) {
	ci.Parallel(t)
	b := newConsoleBench(t, func(c *config.Config) { c.DisableRemoteExec = true })
	handler, err := b.client.StreamingRpcHandler("Allocations.Console")
	must.NoError(t, err)
	openConsole(t, handler, b.request(b.root.SecretID)).mustBeRefused(0, structs.ErrPermissionDenied.Error())
	must.Zero(t, b.driver.opens())
}

func TestConsole_Refuses(t *testing.T) {
	ci.Parallel(t)
	b := newConsoleBench(t, nil)
	handler, err := b.client.StreamingRpcHandler("Allocations.Console")
	must.NoError(t, err)
	for _, tc := range []struct {
		name   string
		change func(*cstructs.AllocConsoleRequest)
		open   error
		code   int64
		text   string
	}{
		{"no allocation", func(r *cstructs.AllocConsoleRequest) { r.AllocID = "" }, nil, 400, "alloc id"},
		{"unknown allocation", func(r *cstructs.AllocConsoleRequest) { r.AllocID = uuid.Generate() }, nil, 404, "Unknown allocation"},
		{"no task", func(r *cstructs.AllocConsoleRequest) { r.Task = "" }, nil, 400, "task"},
		{"unknown task", func(r *cstructs.AllocConsoleRequest) { r.Task = "db" }, nil, 400, `unknown task name "db"`},
		{"no VM", nil, drivers.ErrNoConsole, 400, "only a VM has a console"},
		{"no error and no console", nil, nil, 400, "only a VM has a console"},
		{"in use", nil, drivers.ErrConsoleInUse, 409, "the console is in use"},
		{"ended", nil, drivers.ErrTaskNotFound, 404, "is not running"},
		{"another error", nil, errors.New("the hypervisor is away"), 500, "the hypervisor is away"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b.driver.set(func(string, bool) (drivers.Console, error) { return nil, tc.open })
			req := b.request(b.root.SecretID)
			if tc.change != nil {
				tc.change(req)
			}
			openConsole(t, handler, req).mustBeRefused(tc.code, tc.text)
		})
	}
}

// Who has no token cannot fill the audit log: nothing of what is too long gets into it.
func TestConsole_LongValues(t *testing.T) {
	ci.Parallel(t)
	b := newConsoleBench(t, nil)
	handler, err := b.client.StreamingRpcHandler("Allocations.Console")
	must.NoError(t, err)
	long := strings.Repeat("x", 200_000)
	for i, tc := range []struct {
		change func(*cstructs.AllocConsoleRequest)
		code   int64
		text   string
		field  string // of the audit record
		value  string
	}{
		{func(r *cstructs.AllocConsoleRequest) { r.AllocID += "0" }, 400, "the allocation ID has 37 bytes, and 36 are allowed",
			"console_alloc_id", "(37 bytes)"},
		{func(r *cstructs.AllocConsoleRequest) { r.Task = long[:256] }, 400, "the task has 256 bytes, and 255 are allowed",
			"console_task", "(256 bytes)"},
		{func(r *cstructs.AllocConsoleRequest) { r.AllocID, r.Task = long, long }, 400, "200000 bytes", "console_alloc_id", "(200000 bytes)"},
		{func(r *cstructs.AllocConsoleRequest) { r.Task = long[:255] }, 0, "ACL token is invalid", "console_task", long[:255]},
		{func(r *cstructs.AllocConsoleRequest) {
			r.Region, r.Namespace, r.Filter, r.Prefix, r.NextToken = long, long, long, long, long
		}, 0, "ACL token is invalid", "console_task", b.task},
	} {
		req := b.request(long)
		tc.change(req)
		openConsole(t, handler, req).mustBeRefused(tc.code, tc.text)
		record := b.auditRecords(t, i+1)[i]
		must.Eq(t, tc.value, record[tc.field].(string))
		all, err := json.Marshal(record)
		must.NoError(t, err)
		must.Less(t, 1500, len(all))
	}
}

// A driver without a console, as each external one is.
func TestConsole_NotAVM(t *testing.T) {
	ci.Parallel(t)
	b := newConsoleBench(t, func(c *config.Config) { c.PluginLoader = nil })
	handler, err := b.client.StreamingRpcHandler("Allocations.Console")
	must.NoError(t, err)
	openConsole(t, handler, b.request(b.root.SecretID)).mustBeRefused(400, `task "`+b.task+`" has no console: only a VM has a console`)
}

// The start and the end are in the audit log, with who it was, and nothing of what was shown or
// typed.
func TestConsole_LogsNoContent(t *testing.T) {
	ci.Parallel(t)
	b := newConsoleBench(t, nil)
	handler, err := b.client.StreamingRpcHandler("Allocations.Console")
	must.NoError(t, err)
	console := newTestConsole("SHOWN-secret")
	var tookOver bool
	b.driver.set(func(_ string, takeOver bool) (drivers.Console, error) {
		tookOver = takeOver
		return console, nil
	})
	token := b.token(t, "console", namespaceRules("default", acl.NamespaceCapabilityVMConsole))
	req := b.request(token.SecretID)
	req.TakeOver = true

	user := openConsole(t, handler, req)
	text, rpcErr := user.next()
	must.Nil(t, rpcErr)
	must.Eq(t, "SHOWN-secret", text)
	user.write("TYPED-secret")
	text, rpcErr = user.next()
	must.Nil(t, rpcErr)
	must.Eq(t, "TYPED-secret", text)
	must.True(t, tookOver)
	console.end(drivers.ErrConsoleTaken)
	user.mustBeRefused(409, "another client has taken over the console")
	<-user.ended

	write := b.token(t, "write", mock.NamespacePolicy("default", acl.PolicyWrite, nil))
	openConsole(t, handler, b.request(write.SecretID)).mustBeRefused(0, "Permission denied")

	records := b.auditRecords(t, 3)
	for i, want := range []map[string]any{
		{"phase": "start", "token_name": token.Name, "accessor_id": token.AccessorID, "take_over": true},
		{"phase": "end", "token_name": token.Name, "accessor_id": token.AccessorID, "take_over": true,
			"reason": drivers.ErrConsoleTaken.Error()},
		{"phase": "start", "token_name": write.Name, "result": "denied", "take_over": false},
	} {
		want["operation"], want["console_alloc_id"], want["console_task"] = "Allocations.Console", b.alloc.ID, b.task
		for key, value := range want {
			must.Eq(t, value, records[i][key], must.Sprintf("record %d, %s", i, key))
		}
	}
	must.Eq(t, records[0]["console_id"], records[1]["console_id"])
	must.NotEq(t, records[0]["console_id"], records[2]["console_id"])
	log := b.log.String()
	for _, secret := range []string{"SHOWN", "TYPED", token.SecretID, "U0hPV04", "VFlQRUQ"} { // also in base64
		must.StrNotContains(t, log, secret)
	}
}

func (b *consoleBench) auditRecords(t *testing.T, want int) (records []map[string]any) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		records = nil
		for line := range strings.Lines(b.log.String()) {
			var record map[string]any
			if json.Unmarshal([]byte(line), &record) == nil && record["audit"] == true {
				records = append(records, record)
			}
		}
		if len(records) != want {
			return fmt.Errorf("%d records", len(records))
		}
		return nil
	}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	return records
}

// When the client ends, it says so to the user, and the VM keeps its console.
func TestConsole_EndsWithTheClient(t *testing.T) {
	ci.Parallel(t)
	b := newConsoleBench(t, nil)
	handler, err := b.client.StreamingRpcHandler("Allocations.Console")
	must.NoError(t, err)
	console := newTestConsole("login: ")
	b.driver.set(func(string, bool) (drivers.Console, error) { return console, nil })
	user := openConsole(t, handler, b.request(b.root.SecretID))
	_, rpcErr := user.next()
	must.Nil(t, rpcErr)
	go func() { _ = b.client.Shutdown() }()
	user.mustBeRefused(0, "the agent of the node ends")
	<-user.ended
	<-console.closed
}

// testStream is the stream of a user.
type testStream struct {
	in   chan string   // closed when the connection is cut
	out  chan string   // nobody reads it: the network takes no more
	full chan struct{} // closed when sending fails
	cut  chan struct{}
}

func (s *testStream) Recv() (*drivers.ExecTaskStreamingRequestMsg, error) {
	select {
	case text, ok := <-s.in:
		if ok {
			return &drivers.ExecTaskStreamingRequestMsg{Stdin: &dproto.ExecTaskStreamingIOOperation{Data: []byte(text)}}, nil
		}
	case <-s.cut:
	}
	return nil, errors.New("the connection is cut")
}

func (s *testStream) Send(m *drivers.ExecTaskStreamingResponseMsg) error {
	select {
	case s.out <- string(m.Stdout.Data):
		return nil
	case <-s.full:
	case <-s.cut:
	}
	return errors.New("the connection is cut")
}

// The reason of the end does not wait for a user who takes nothing.
func TestConsole_TellEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		user, conn := net.Pipe()
		defer user.Close()
		start := time.Now()
		tellConsoleEnd(conn, codec.NewEncoder(conn, structs.MsgpackHandle), drivers.ErrConsoleTaken)
		must.Eq(t, consoleEndTimeout, time.Since(start))
	})

	for why, code := range map[error]int64{
		drivers.ErrConsoleTaken: http.StatusConflict,
		errConsoleVMEnded:       http.StatusNotFound,
		errConsoleClientEnds:    http.StatusInternalServerError,
		errConsoleNoReason:      http.StatusInternalServerError,
		errLoginExpired:         http.StatusForbidden,
		// The text can have the name of a job in it
		&loginEnd{`no right to the job "closed-shop"`}: http.StatusForbidden,
		errConsoleUserGone:  0, // nobody is there to be told
		errConsoleUserStuck: 0,
	} {
		var sent bytes.Buffer
		tellConsoleEnd(io.NopCloser(nil), codec.NewEncoder(&sent, structs.MsgpackHandle), why)
		if code == 0 {
			must.Zero(t, sent.Len())
			continue
		}
		var got cstructs.StreamErrWrapper
		must.NoError(t, codec.NewDecoder(&sent, structs.MsgpackHandle).Decode(&got))
		must.Eq(t, why.Error(), got.Error.Message)
		must.Eq(t, code, *got.Error.Code)
	}
}

func TestConsoleSession(t *testing.T) {
	type side struct {
		stream  *testStream
		console *testConsole
		result  chan error
		ended   chan error // the reason, as soon as it is known
		cancel  context.CancelCauseFunc
	}
	run := func(name string, test func(t *testing.T, s *side)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				s := &side{console: newTestConsole("login: "), result: make(chan error, 1), ended: make(chan error, 2), cancel: cancel}
				s.stream = &testStream{in: make(chan string), out: make(chan string), full: make(chan struct{}),
					cut: make(chan struct{})}
				var once sync.Once
				cut := func() { once.Do(func() { close(s.stream.cut) }) }
				go func() {
					why := runConsole(ctx, s.stream, s.console, cut, func(why error) { s.ended <- why })
					cut() // as the handler does
					s.result <- why
				}()
				test(t, s)
				<-s.console.closed
				must.Eq(t, 1, len(s.ended))
				// synctest fails if a goroutine is left
			})
		})
	}
	run("cut connection", func(t *testing.T, s *side) {
		must.Eq(t, "login: ", <-s.stream.out)
		close(s.stream.in)
		must.ErrorIs(t, <-s.result, errConsoleUserGone)
	})
	run("end of the VM", func(t *testing.T, s *side) {
		must.Eq(t, "login: ", <-s.stream.out)
		s.console.end(io.EOF)
		must.ErrorIs(t, <-s.result, errConsoleVMEnded)
	})
	run("taken over", func(t *testing.T, s *side) {
		must.Eq(t, "login: ", <-s.stream.out)
		s.console.end(drivers.ErrConsoleTaken)
		must.ErrorIs(t, <-s.result, drivers.ErrConsoleTaken)
	})
	run("end of the client", func(t *testing.T, s *side) {
		must.Eq(t, "login: ", <-s.stream.out)
		s.cancel(errConsoleClientEnds)
		must.ErrorIs(t, <-s.result, errConsoleClientEnds)
	})
	run("sending fails", func(t *testing.T, s *side) {
		close(s.stream.full)
		must.ErrorIs(t, <-s.result, errConsoleUserGone)
	})
	run("end of the client while the user takes nothing", func(t *testing.T, s *side) {
		synctest.Wait()
		s.cancel(errConsoleClientEnds)
		start := time.Now()
		must.ErrorIs(t, <-s.result, errConsoleClientEnds)
		must.Eq(t, consoleEndTimeout, time.Since(start))
	})
	run("taken over while the user takes nothing", func(t *testing.T, s *side) {
		time.Sleep(time.Minute)
		s.console.end(drivers.ErrConsoleTaken)
		synctest.Wait()
		must.Eq(t, 1, len(s.ended)) // the audit log does not wait for this user
		start := time.Now()
		must.ErrorIs(t, <-s.result, drivers.ErrConsoleTaken)
		must.Eq(t, consoleEndTimeout, time.Since(start))
	})
	run("end of the VM while the user takes nothing", func(t *testing.T, s *side) {
		time.Sleep(time.Minute)
		s.console.end(io.EOF)
		start := time.Now()
		must.ErrorIs(t, <-s.result, errConsoleVMEnded)
		must.Eq(t, consoleEndTimeout, time.Since(start))
	})
	run("end of the VM with a user who is slow", func(t *testing.T, s *side) {
		s.console.rest = []string{"kernel ", "panic ", "- not ", "syncing"}
		s.console.end(io.EOF)
		text := ""
		for range 5 {
			time.Sleep(consoleEndTimeout - time.Second)
			text += <-s.stream.out
		}
		must.Eq(t, "login: kernel panic - not syncing", text)
		must.ErrorIs(t, <-s.result, errConsoleVMEnded)
	})
	run("end of the VM with a user behind a slow line", func(t *testing.T, s *side) {
		must.Eq(t, "login: ", <-s.stream.out)
		s.console.rest = []string{strings.Repeat("x", 9000)}
		s.console.end(io.EOF)
		for left := 9000; left > 0; {
			n := len(<-s.stream.out)
			must.LessEq(t, 4096, n)
			left -= n
			time.Sleep(29 * time.Second)
		}
		must.ErrorIs(t, <-s.result, errConsoleVMEnded)
	})
	run("end without a reason", func(t *testing.T, s *side) {
		must.Eq(t, "login: ", <-s.stream.out)
		s.console.end(nil)
		must.EqError(t, <-s.result, "the console has ended")
	})
	run("end of the client while the VM has ended", func(t *testing.T, s *side) {
		s.console.rest = slices.Repeat([]string{"text"}, 100)
		s.console.end(io.EOF)
		must.Eq(t, "login: ", <-s.stream.out)
		s.cancel(errConsoleClientEnds)
		synctest.Wait()
		<-s.stream.out // this one was on its way
		start := time.Now()
		must.ErrorIs(t, <-s.result, errConsoleVMEnded)
		must.Zero(t, time.Since(start))
	})
	run("end of the VM, and then the user takes nothing more", func(t *testing.T, s *side) {
		s.console.rest = slices.Repeat([]string{"text"}, 100)
		s.console.end(io.EOF)
		must.Eq(t, "login: ", <-s.stream.out)
		start := time.Now()
		must.ErrorIs(t, <-s.result, errConsoleVMEnded)
		must.Eq(t, consoleEndTimeout, time.Since(start))
	})
	run("a user who takes nothing", func(t *testing.T, s *side) {
		start := time.Now()
		must.ErrorIs(t, <-s.result, errConsoleUserStuck)
		must.Eq(t, consoleSendTimeout, time.Since(start))
	})
	run("a guest that takes no input", func(t *testing.T, s *side) {
		must.Eq(t, "login: ", <-s.stream.out)
		s.console.deaf.Store(true)
		s.stream.in <- "a"
		synctest.Wait()
		s.stream.in <- "b"
		close(s.stream.in) // the end is seen all the same
		must.ErrorIs(t, <-s.result, errConsoleUserGone)
	})
	run("too much input for the guest", func(t *testing.T, s *side) {
		must.Eq(t, "login: ", <-s.stream.out)
		s.console.deaf.Store(true)
		text := strings.Repeat("x", consoleInputLimit/2)
		for range 3 { // the guest has the first one
			s.stream.in <- text
			synctest.Wait()
			must.Zero(t, len(s.result))
		}
		s.stream.in <- "y"
		must.ErrorIs(t, <-s.result, errConsoleInputFull)
	})
	run("no input for long", func(t *testing.T, s *side) {
		must.Eq(t, "login: ", <-s.stream.out)
		time.Sleep(24 * time.Hour)
		s.stream.in <- "x"
		must.Eq(t, "x", <-s.stream.out)
		s.console.end(io.EOF)
		must.ErrorIs(t, <-s.result, errConsoleVMEnded)
	})
}
