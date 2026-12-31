// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	mockdriver "github.com/bacanoo-io/norca/norca/drivers/mock"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/loader"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dproto "github.com/bacanoo-io/norca/norca/plugins/drivers/proto"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// consoleStream is a stream of the console, as its user has it.
type consoleStream struct {
	t       *testing.T
	encoder *codec.Encoder
	decoder *codec.Decoder
}

func openConsoleStream(t *testing.T, handler structs.StreamingRpcHandler, req *cstructs.AllocConsoleRequest) *consoleStream {
	t.Helper()
	user, conn := net.Pipe()
	go handler(conn)
	t.Cleanup(func() { user.Close() })
	must.NoError(t, user.SetDeadline(time.Now().Add(20*time.Second)))
	s := &consoleStream{t: t, encoder: codec.NewEncoder(user, structs.MsgpackHandle), decoder: codec.NewDecoder(user, structs.MsgpackHandle)}
	must.NoError(t, s.encoder.Encode(req))
	return s
}

func (s *consoleStream) next() (string, *cstructs.RpcError) {
	s.t.Helper()
	var msg cstructs.StreamErrWrapper
	must.NoError(s.t, s.decoder.Decode(&msg))
	if msg.Error != nil {
		return "", msg.Error
	}
	var frame drivers.ExecTaskStreamingResponseMsg
	must.NoError(s.t, json.Unmarshal(msg.Payload, &frame))
	must.NotNil(s.t, frame.Stdout)
	return string(frame.Stdout.Data), nil
}

// The server refuses who has no right for the console, before it looks for the node. The node
// checks it again.
func TestConsole_Rights(t *testing.T) {
	ci.Parallel(t)
	f, cleanup := newExecPolicyFixture(t)
	defer cleanup()
	sink := &auditSink{}
	f.srv.logger.RegisterSink(sink)
	handler, err := f.srv.StreamingRpcHandler("Allocations.Console")
	must.NoError(t, err)
	store := f.srv.State()
	index, err := store.LatestIndex()
	must.NoError(t, err)
	token := func(name, rules string) string {
		index += 10
		return mock.CreatePolicyAndToken(t, store, index, name, rules).SecretID
	}
	console := []string{acl.NamespaceCapabilityVMConsole}
	right := token("console", mock.NamespacePolicy("default", "", console))
	holder := mock.CreateToken(t, store, index+5, []string{"console", "ctrl-policy"}).SecretID

	namespace := "default"
	refusal := func(alloc *structs.Allocation, token string) *cstructs.RpcError {
		t.Helper()
		_, rpcErr := openConsoleStream(t, handler, &cstructs.AllocConsoleRequest{AllocID: alloc.ID, Task: "web",
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: namespace, AuthToken: token}}).next()
		must.NotNil(t, rpcErr)
		return rpcErr
	}
	for name, token := range map[string]string{
		"write":           token("write", mock.NamespacePolicy("default", acl.PolicyWrite, nil)),
		"exec":            f.exec.SecretID,
		"exec and bound":  f.execHolder.SecretID,
		"other namespace": token("other", mock.NamespacePolicy("other", "", console)),
		"no token":        "",
		"unknown token":   uuid.Generate(),
	} {
		namespace = "default"
		must.Eq(t, structs.ErrPermissionDenied.Error(), refusal(f.ctrlAlloc, token).Message, must.Sprint(name))
		namespace = "other" // that of the allocation counts
		must.Eq(t, structs.ErrPermissionDenied.Error(), refusal(f.ctrlAlloc, token).Message, must.Sprint(name))
	}

	denied := refusal(f.ctrlAlloc, right)
	must.StrContains(t, denied.Message, `doesn't hold "ctrl-policy"`)
	must.StrContains(t, denied.Message, "console")
	must.NotNil(t, denied.Code)
	must.Eq(t, 403, *denied.Code)

	// These go on to the node, which the mock allocation does not have
	for _, tc := range []struct {
		alloc *structs.Allocation
		token string
	}{{f.plainAlloc, right}, {f.ctrlAlloc, holder}, {f.ctrlAlloc, f.root.SecretID}} {
		must.StrContains(t, refusal(tc.alloc, tc.token).Message, "Unknown node")
	}

	// Who is refused here never comes to the node, so this server writes it down
	text := sink.String()
	must.Eq(t, 13, strings.Count(text, "Allocations.Console"))
	must.StrContains(t, text, f.ctrlAlloc.ID)
	must.StrNotContains(t, text, right)
}

func TestConsole_ServerRefuses(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	sink := &auditSink{}
	s.logger.RegisterSink(sink)
	handler, err := s.StreamingRpcHandler("Allocations.Console")
	must.NoError(t, err)
	for _, tc := range []struct {
		alloc, region string
		code          int64
		text          string
	}{
		{"", "global", 400, "missing AllocID"},
		{strings.Repeat("x", 37), "global", 400, "the allocation ID has 37 bytes, and 36 are allowed"},
		{uuid.Generate(), "global", 404, "Unknown allocation"},
		{uuid.Generate(), "two", 400, structs.RegionNotServedMsg("two")},
	} {
		_, rpcErr := openConsoleStream(t, handler, &cstructs.AllocConsoleRequest{AllocID: tc.alloc, Task: "web",
			QueryOptions: structs.QueryOptions{Region: tc.region}}).next()
		must.NotNil(t, rpcErr)
		must.StrContains(t, rpcErr.Message, tc.text)
		must.NotNil(t, rpcErr.Code)
		must.Eq(t, tc.code, *rpcErr.Code)
	}
	must.Eq(t, "", sink.String()) // nobody was denied
}

// The node asks this, whichever way the user came to it.
func TestAlloc_CheckConsoleBoundPolicies(t *testing.T) {
	ci.Parallel(t)
	f, cleanup := newExecPolicyFixture(t)
	defer cleanup()
	store := f.srv.State()
	index, err := store.LatestIndex()
	must.NoError(t, err)
	right := mock.CreatePolicyAndToken(t, store, index+1, "console",
		mock.NamespacePolicy("default", "", []string{acl.NamespaceCapabilityVMConsole}))
	holder := mock.CreateToken(t, store, index+5, []string{"console", "ctrl-policy"})
	check := func(alloc *structs.Allocation, token *structs.ACLToken) error {
		var reply structs.GenericResponse
		return f.call("Alloc.CheckConsoleBoundPolicies", &structs.AllocSpecificRequest{AllocID: alloc.ID,
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: token.SecretID}}, &reply)
	}

	must.NoError(t, check(f.ctrlAlloc, holder))
	must.NoError(t, check(f.ctrlAlloc, f.root))
	must.NoError(t, check(f.plainAlloc, right))
	err = check(f.ctrlAlloc, right)
	must.ErrorContains(t, err, "403,Permission denied")
	must.ErrorContains(t, err, `"ctrl-policy"`)
	err = check(f.childAlloc, right)
	must.ErrorContains(t, err, `"cron-policy"`)

	// The right for exec is another one, and its holder learns nothing here. The other way round
	// it is the same
	err = check(f.ctrlAlloc, f.exec)
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
	must.StrNotContains(t, err.Error(), "ctrl-policy")
	err = f.check(f.ctrlAlloc.ID, right.SecretID)
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
	must.StrNotContains(t, err.Error(), "ctrl-policy")
}

// echoDriver has the tasks of the mock driver as VMs. What is written to the console comes back.
type echoDriver struct{ drivers.DriverPlugin }

type echoConsole struct {
	io.Reader
	*io.PipeWriter
}

func (echoConsole) Done() <-chan struct{} { return nil }

func (echoConsole) Err() error { return nil }

func (echoDriver) OpenConsole(context.Context, string, bool) (drivers.Console, error) {
	r, w := io.Pipe()
	return echoConsole{io.MultiReader(strings.NewReader("login: "), r), w}, nil
}

// A server that has no connection to the node of the VM passes the console on to one that has.
func TestConsole_ForwardedBetweenServers(t *testing.T) {
	ci.Parallel(t)
	two := func(c *Config) { c.BootstrapExpect = 2 }
	near, cleanupNear := TestServer(t, two)
	defer cleanupNear()
	far, cleanupFar := TestServer(t, two)
	defer cleanupFar()
	TestJoin(t, near, far)
	testutil.WaitForLeader(t, near.RPC)
	testutil.WaitForLeader(t, far.RPC)

	plugins, err := loader.NewPluginLoader(&loader.PluginLoaderConfig{
		Logger: testlog.HCLogger(t), SupportedVersions: loader.AgentSupportedApiVersions,
		InternalPlugins: map[loader.PluginID]*loader.InternalPluginConfig{
			{Name: "mock_driver", PluginType: base.PluginTypeDriver}: {Factory: func(ctx context.Context, logger hclog.Logger) any {
				return echoDriver{mockdriver.NewMockDriver(ctx, logger)}
			}},
		},
	})
	must.NoError(t, err)
	c, cleanup := client.TestClient(t, func(c *config.Config) {
		c.Servers = []string{near.config.RPCAddr.String()}
		c.PluginLoader = plugins
	})
	defer func() { _ = cleanup() }()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(near.connectedNodes()) == 1 }),
		wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))
	far.nodeConnsLock.Lock()
	delete(far.nodeConns, c.NodeID())
	far.nodeConnsLock.Unlock()

	alloc := mock.BatchAlloc()
	alloc.NodeID = c.NodeID()
	alloc.Job.TaskGroups[0].Count = 1
	alloc.Job.TaskGroups[0].Tasks[0].Config = map[string]any{"run_for": "10m"}
	for _, s := range []*Server{near, far} {
		must.NoError(t, s.State().UpsertJob(structs.MsgTypeTestSetup, 999, nil, alloc.Job.Copy()))
		must.NoError(t, s.State().UpsertAllocs(structs.MsgTypeTestSetup, 1003, []*structs.Allocation{alloc.Copy()}))
	}
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		now, err := near.State().AllocByID(nil, alloc.ID)
		if err != nil || now.ClientStatus != structs.AllocClientStatusRunning {
			return fmt.Errorf("the allocation does not run: %w", err)
		}
		return nil
	}), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))

	for name, s := range map[string]interface {
		StreamingRpcHandler(string) (structs.StreamingRpcHandler, error)
	}{"node": c, "server of the node": near, "other server": far} {
		handler, err := s.StreamingRpcHandler("Allocations.Console")
		must.NoError(t, err)
		stream := openConsoleStream(t, handler, &cstructs.AllocConsoleRequest{AllocID: alloc.ID,
			Task: alloc.Job.TaskGroups[0].Tasks[0].Name, QueryOptions: structs.QueryOptions{Region: "global"}})
		text, rpcErr := stream.next()
		must.Nil(t, rpcErr, must.Sprint(name))
		must.Eq(t, "login: ", text)
		must.NoError(t, stream.encoder.Encode(&drivers.ExecTaskStreamingRequestMsg{Stdin: &dproto.ExecTaskStreamingIOOperation{Data: []byte("root\r")}}))
		text, rpcErr = stream.next()
		must.Nil(t, rpcErr)
		must.Eq(t, "root\r", text)
	}
}
