// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// taskAPICredentials are secrets that a caller of the Task API can hold.
type taskAPICredentials struct {
	management  string
	noRights    string // an ACL token without any policy
	expired     string // an ACL token whose time is over
	node        string // the secret of the node that runs the tasks
	running     string // the identity of a running task
	ended       string // the identity of a task whose allocation has ended
	wrongSigned string // the running identity with the signature of the other
}

// startTaskAPIAgents starts a server, and a client in the same agent or in one
// of its own. The Task API is that of the agent with the client.
func startTaskAPIAgents(t *testing.T, aclEnabled, clientOnly bool) (server, client *TestAgent) {
	t.Helper()
	server = NewTestAgent(t, "server", func(c *Config) {
		c.ACL.Enabled = aclEnabled
		c.Client.Enabled = !clientOnly
	})
	t.Cleanup(server.Shutdown)
	client = server
	if clientOnly {
		client = NewTestAgent(t, "client", func(c *Config) {
			c.ACL.Enabled = aclEnabled
			c.Server.Enabled = false
			c.Client.Servers = []string{fmt.Sprintf("127.0.0.1:%d", server.Config.Ports.RPC)}
		})
		t.Cleanup(client.Shutdown)
	}
	testutil.WaitForLeader(t, server.RPC)
	return server, client
}

func makeTaskAPICredentials(t *testing.T, server, client *TestAgent) taskAPICredentials {
	t.Helper()
	state := server.Agent.server.State()

	var creds taskAPICredentials
	if server.RootToken != nil {
		creds.management = server.RootToken.SecretID
	}

	noRights := mock.ACLToken()
	noRights.Policies = []string{"does-not-exist"}
	expired := mock.ACLToken()
	expired.Type = structs.ACLManagementToken
	expired.Policies = nil
	expired.ExpirationTime = pointer.Of(time.Now().Add(-time.Minute))
	must.NoError(t, state.UpsertACLTokens(structs.MsgTypeTestSetup, 100,
		[]*structs.ACLToken{noRights, expired}))
	creds.noRights, creds.expired = noRights.SecretID, expired.SecretID

	identityOf := func(job *structs.Job) string {
		allocs := testutil.WaitForRunningWithToken(t, server.RPC, job, creds.management)
		must.Len(t, 1, allocs)
		must.Eq(t, structs.AllocClientStatusRunning, allocs[0].ClientStatus)
		alloc, err := state.AllocByID(nil, allocs[0].ID)
		must.NoError(t, err)
		must.MapContainsKey(t, alloc.SignedIdentities, "t")
		return alloc.SignedIdentities["t"]
	}
	creds.running = identityOf(mock.MinJob())

	endedJob := mock.MinJob()
	creds.ended = identityOf(endedJob)
	must.NoError(t, server.RPC("Job.Deregister", &structs.JobDeregisterRequest{
		JobID: endedJob.ID,
		WriteRequest: structs.WriteRequest{
			Region: endedJob.Region, Namespace: endedJob.Namespace, AuthToken: creds.management,
		},
	}, &structs.JobDeregisterResponse{}))
	testutil.WaitForJobAllocStatusWithToken(t, server.RPC, endedJob,
		map[string]int{structs.AllocClientStatusComplete: 1}, creds.management)

	running, ended := strings.Split(creds.running, "."), strings.Split(creds.ended, ".")
	must.Len(t, 3, running)
	must.Len(t, 3, ended)
	creds.wrongSigned = running[0] + "." + running[1] + "." + ended[2]

	node, err := state.NodeByID(nil, client.Agent.Client().NodeID())
	must.NoError(t, err)
	must.NotNil(t, node)
	creds.node = node.SecretID
	return creds
}

// askTaskAPI sends a request over the listener behind the sockets of the
// tasks.
func askTaskAPI(t *testing.T, agent *TestAgent, path string, header http.Header) (int, string) {
	t.Helper()
	transport := &http.Transport{DialContext: agent.builtinDialer.DialContext}
	defer transport.CloseIdleConnections()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://task-api"+path, nil)
	must.NoError(t, err)
	req.Header = header
	resp, err := (&http.Client{Transport: transport, Timeout: 30 * time.Second}).Do(req)
	must.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	must.NoError(t, err)
	return resp.StatusCode, string(body)
}

func withToken(secret string) http.Header {
	return http.Header{"X-Nomad-Token": {secret}}
}

func withBearer(secret string) http.Header {
	return http.Header{"Authorization": {"Bearer " + secret}}
}

// TestHTTPServer_TaskAPI_Authentication asks the Task API for the address of
// the leader, which the HTTP API tells everybody. The Task API must tell it
// only to a caller with a valid ACL token or workload identity.
func TestHTTPServer_TaskAPI_Authentication(t *testing.T) {
	ci.Parallel(t)

	const (
		path = "/v1/status/leader"
		// anyRefusal is for credentials whose status code is not settled.
		anyRefusal = 0
	)

	type caller struct {
		name   string
		header http.Header
		code   int
	}
	check := func(t *testing.T, server, client *TestAgent, callers []caller) {
		leader := fmt.Sprintf("127.0.0.1:%d", server.Config.Ports.RPC)

		// Without a token the HTTP API answers, so a refusal below comes from
		// the Task API and not from the endpoint.
		resp, err := http.Get(client.HTTPAddr() + path)
		must.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		must.NoError(t, err)
		must.NoError(t, resp.Body.Close())
		must.Eq(t, http.StatusOK, resp.StatusCode)
		must.StrContains(t, string(body), leader)

		for _, tc := range callers {
			t.Run(tc.name, func(t *testing.T) {
				code, body := askTaskAPI(t, client, path, tc.header)
				if tc.code == anyRefusal {
					must.GreaterEq(t, http.StatusBadRequest, code, must.Sprintf("body: %s", body))
				} else {
					must.Eq(t, tc.code, code, must.Sprintf("body: %s", body))
				}
				if tc.code == http.StatusOK {
					must.StrContains(t, body, leader)
					return
				}
				must.StrNotContains(t, body, leader)
				if tc.code != anyRefusal {
					must.Eq(t, http.StatusText(tc.code), body)
				}
			})
		}
	}

	for _, clientOnly := range []bool{true, false} {
		t.Run(fmt.Sprintf("ACL on/client only %v", clientOnly), func(t *testing.T) {
			server, client := startTaskAPIAgents(t, true, clientOnly)
			creds := makeTaskAPICredentials(t, server, client)

			// The anonymous policy does not open the Task API.
			mock.CreatePolicy(t, server.Agent.server.State(), 110, "anonymous",
				mock.NamespacePolicy("default", "write", nil))

			check(t, server, client, []caller{
				{name: "no token", code: http.StatusUnauthorized},
				{name: "another scheme", header: http.Header{"Authorization": {"Basic " + creds.management}}, code: http.StatusUnauthorized},
				{name: "unknown token", header: withToken(uuid.Generate()), code: http.StatusForbidden},
				{name: "secret of a node", header: withToken(creds.node), code: http.StatusForbidden},
				{name: "no token at all but text", header: withToken("nonsense"), code: anyRefusal},
				{name: "expired token", header: withToken(creds.expired), code: anyRefusal},
				{name: "identity of an ended allocation", header: withBearer(creds.ended), code: anyRefusal},
				{name: "identity with a wrong signature", header: withBearer(creds.wrongSigned), code: anyRefusal},
				{name: "management token", header: withToken(creds.management), code: http.StatusOK},
				{name: "token without rights", header: withBearer(creds.noRights), code: http.StatusOK},
				{name: "identity of a running allocation", header: withBearer(creds.running), code: http.StatusOK},
			})

			// Behind the authentication the rights of the caller decide.
			jobs := "/v1/jobs"
			code, body := askTaskAPI(t, client, jobs, nil)
			must.Eq(t, http.StatusUnauthorized, code, must.Sprintf("body: %s", body))
			code, body = askTaskAPI(t, client, jobs, withToken(creds.noRights))
			must.Eq(t, http.StatusForbidden, code)
			must.Eq(t, structs.ErrPermissionDenied.Error(), body)
			code, body = askTaskAPI(t, client, jobs, withToken(creds.management))
			must.Eq(t, http.StatusOK, code, must.Sprintf("body: %s", body))
		})
	}

	// Without ACLs there are no valid ACL tokens. The identity of a task is
	// what opens the Task API then.
	t.Run("ACL off", func(t *testing.T) {
		server, client := startTaskAPIAgents(t, false, true)
		creds := makeTaskAPICredentials(t, server, client)

		check(t, server, client, []caller{
			{name: "no token", code: http.StatusUnauthorized},
			{name: "unknown token", header: withToken(uuid.Generate()), code: http.StatusForbidden},
			{name: "secret of a node", header: withToken(creds.node), code: http.StatusForbidden},
			{name: "no token at all but text", header: withToken("nonsense"), code: http.StatusForbidden},
			{name: "expired token", header: withToken(creds.expired), code: http.StatusForbidden},
			{name: "identity of an ended allocation", header: withBearer(creds.ended), code: http.StatusForbidden},
			{name: "identity with a wrong signature", header: withBearer(creds.wrongSigned), code: http.StatusForbidden},
			{name: "identity of a running allocation", header: withBearer(creds.running), code: http.StatusOK},
		})
	})
}
