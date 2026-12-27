// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"context"
	"errors"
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
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// badCredential is a secret that every agent has to refuse.
type badCredential struct {
	name   string
	secret string
	// reason is what is wrong with it: an endpoint that resolves the token
	// itself says so, the others only that the request is denied.
	reason error
}

// startRefusingAgents starts a server that also runs a client, an agent with
// only a client, and returns them with secrets that they have to refuse.
func startRefusingAgents(t *testing.T) (server, client *TestAgent, creds []badCredential) {
	t.Helper()
	server = NewTestAgent(t, "server", func(c *Config) { c.ACL.Enabled = true })
	t.Cleanup(server.Shutdown)
	testutil.WaitForLeader(t, server.RPC)
	client = NewTestAgent(t, "client", func(c *Config) {
		c.ACL.Enabled = true
		c.Server.Enabled = false
		c.Client.Servers = []string{fmt.Sprintf("127.0.0.1:%d", server.Config.Ports.RPC)}
	})
	t.Cleanup(client.Shutdown)
	state := server.Agent.server.State()

	expired := mock.ACLManagementToken()
	expired.ExpirationTime = pointer.Of(time.Now().Add(-time.Minute))
	must.NoError(t, state.UpsertACLTokens(structs.MsgTypeTestSetup, 100, []*structs.ACLToken{expired}))

	identityOf := func(job *structs.Job) string {
		allocs := testutil.WaitForRunningWithToken(t, server.RPC, job, server.RootToken.SecretID)
		must.Len(t, 1, allocs)
		alloc, err := state.AllocByID(nil, allocs[0].ID)
		must.NoError(t, err)
		identity := alloc.SignedIdentities["t"]
		must.NotEq(t, "", identity)
		return identity
	}
	running := identityOf(mock.MinJob())
	endedJob := mock.MinJob()
	ended := identityOf(endedJob)
	must.NoError(t, server.RPC("Job.Deregister", &structs.JobDeregisterRequest{
		JobID: endedJob.ID,
		WriteRequest: structs.WriteRequest{
			Region: endedJob.Region, Namespace: endedJob.Namespace, AuthToken: server.RootToken.SecretID,
		},
	}, &structs.JobDeregisterResponse{}))
	testutil.WaitForJobAllocStatusWithToken(t, server.RPC, endedJob,
		map[string]int{structs.AllocClientStatusComplete: 1}, server.RootToken.SecretID)

	// The identity of the running task with the signature of the other.
	signed := running[:strings.LastIndex(running, ".")] + ended[strings.LastIndex(ended, "."):]

	return server, client, []badCredential{
		{"text", "nonsense", structs.ErrTokenInvalid},
		{"unknown token", uuid.Generate(), structs.ErrTokenNotFound},
		{"expired token", expired.SecretID, structs.ErrTokenExpired},
		{"identity of an ended allocation", ended, structs.ErrTokenExpired},
		{"identity with a wrong signature", signed, structs.ErrTokenInvalid},
	}
}

// errorLog collects the error lines of the log of an agent.
func errorLog(t *testing.T, agent *TestAgent) *lockedBuffer {
	t.Helper()
	out := new(lockedBuffer)
	sink := hclog.NewSinkAdapter(&hclog.LoggerOptions{Level: hclog.Error, Output: out})
	agent.logger.RegisterSink(sink)
	t.Cleanup(func() { agent.logger.DeregisterSink(sink) })
	return out
}

// Every endpoint answers a bad credential with 403 and one of the known
// refusals, whether it resolves the token itself or a server does, and the
// request is no error of the agent.
func TestHTTPServer_BadCredentials(t *testing.T) {
	ci.Parallel(t)
	server, client, creds := startRefusingAgents(t)
	nodeID := client.Agent.Client().NodeID()

	type endpoint struct{ method, path string }
	both := []endpoint{
		{http.MethodGet, "/v1/jobs"},
		{http.MethodGet, "/v1/event/stream"},
		{http.MethodGet, "/v1/agent/self"},
		{http.MethodGet, "/v1/agent/monitor"},
		{http.MethodGet, "/v1/agent/monitor?node_id=" + nodeID},
		{http.MethodGet, "/v1/client/stats?node_id=" + nodeID},
		{http.MethodGet, "/v1/client/metadata?node_id=" + nodeID},
	}
	for _, target := range []struct {
		name  string
		agent *TestAgent
		more  []endpoint
	}{
		{name: "server", agent: server, more: []endpoint{
			{http.MethodGet, "/v1/agent/members"},
			{http.MethodGet, "/v1/agent/schedulers"},
			{http.MethodGet, "/v1/agent/schedulers/config"},
			{http.MethodPut, "/v1/agent/schedulers/config"},
			{http.MethodGet, "/v1/operator/snapshot"},
		}},
		{name: "client", agent: client, more: []endpoint{
			{http.MethodGet, "/v1/agent/servers"},
		}},
	} {
		log := errorLog(t, target.agent)
		for _, e := range append(both, target.more...) {
			for _, cred := range creds {
				t.Run(target.name+"/"+e.method+" "+e.path+"/"+cred.name, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					req, err := http.NewRequestWithContext(ctx, e.method, target.agent.HTTPAddr()+e.path, strings.NewReader("{}"))
					must.NoError(t, err)
					req.Header.Set("X-Nomad-Token", cred.secret)
					resp, err := http.DefaultClient.Do(req)
					must.NoError(t, err)
					defer resp.Body.Close()
					body, err := io.ReadAll(resp.Body)
					must.NoError(t, err)

					must.Eq(t, http.StatusForbidden, resp.StatusCode, must.Sprintf("answer: %s", body))
					refusal := structs.RefusalOf(errors.New(string(body)))
					must.True(t, refusal == cred.reason || refusal == structs.ErrPermissionDenied,
						must.Sprintf("answer: %s", body))
				})
			}
		}
		must.SliceEmpty(t, log.lines("[ERROR]"))
	}
}

// The Task API refuses a bad credential with 403 before the endpoint sees the
// request.
func TestHTTPServer_TaskAPI_BadCredentials(t *testing.T) {
	ci.Parallel(t)
	server, client, creds := startRefusingAgents(t)

	for name, agent := range map[string]*TestAgent{"server": server, "client": client} {
		log := errorLog(t, agent)
		transport := &http.Transport{DialContext: agent.builtinDialer.DialContext}
		t.Cleanup(transport.CloseIdleConnections)
		for _, cred := range creds {
			t.Run(name+"/"+cred.name, func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://task-api/v1/status/leader", nil)
				must.NoError(t, err)
				req.Header.Set("Authorization", "Bearer "+cred.secret)
				resp, err := (&http.Client{Transport: transport, Timeout: 30 * time.Second}).Do(req)
				must.NoError(t, err)
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				must.NoError(t, err)
				must.Eq(t, http.StatusForbidden, resp.StatusCode, must.Sprintf("answer: %s", body))
				must.Eq(t, http.StatusText(http.StatusForbidden), string(body))
			})
		}
		must.SliceEmpty(t, log.lines("[ERROR]"))
	}
}
