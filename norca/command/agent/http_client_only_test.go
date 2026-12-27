// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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

// TestHTTPServer_Refusals_ServerAndClientAgent sends the same requests to a
// server and to an agent that is only a client. A client forwards some to the
// servers and answers others itself. Both must refuse the same callers with
// the same status code, and a refused request must change nothing.
func TestHTTPServer_Refusals_ServerAndClientAgent(t *testing.T) {
	ci.Parallel(t)

	server := NewTestAgent(t, "server", func(c *Config) {
		c.ACL.Enabled = true
		c.Client.Enabled = false
	})
	t.Cleanup(server.Shutdown)
	client := NewTestAgent(t, "client", func(c *Config) {
		c.ACL.Enabled = true
		c.Server.Enabled = false
		c.Client.Servers = []string{fmt.Sprintf("127.0.0.1:%d", server.Config.Ports.RPC)}
	})
	t.Cleanup(client.Shutdown)
	testutil.WaitForLeader(t, server.RPC)

	state := server.Agent.server.State()
	nodeID := client.Agent.Client().NodeID()
	testutil.WaitForResult(func() (bool, error) {
		node, err := state.NodeByID(nil, nodeID)
		if err != nil || node == nil {
			return false, fmt.Errorf("no node yet: %v", err)
		}
		return node.Status == structs.NodeStatusReady, fmt.Errorf("node is %s", node.Status)
	}, func(err error) { must.NoError(t, err) })

	mock.CreatePolicy(t, state, 100, "right", mock.NamespacePolicyWithVariables("default", "",
		[]string{"read-job", "submit-job"}, map[string][]string{"open/*": {"read", "write"}})+
		mock.NodePolicy("write")+mock.AgentPolicy("read"))
	right := mock.CreateToken(t, state, 101, []string{"right"})
	// All that the unrelated token may do is in another namespace.
	unrelated := mock.CreatePolicyAndToken(t, state, 102, "unrelated",
		mock.NamespacePolicy("other", "write", nil))
	expired := mock.ACLToken()
	expired.Policies = []string{"right"}
	expired.ExpirationTime = pointer.Of(time.Now().Add(-time.Minute))
	must.NoError(t, state.UpsertACLTokens(structs.MsgTypeTestSetup, 104, []*structs.ACLToken{expired}))

	stored := MockJob()
	stored.ID = pointer.Of("stored")
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 105, nil, ApiJobToStructJob(stored)))

	callers := []struct {
		name   string
		secret string
		// reasonGiven is for a secret that an endpoint which resolves it
		// itself refuses with the reason, and with a code of its own.
		reasonGiven bool
	}{
		{name: "no token"},
		{name: "unknown token", secret: uuid.Generate()},
		{name: "token of another namespace", secret: unrelated.SecretID},
		{name: "expired token", secret: expired.SecretID, reasonGiven: true},
		{name: "no token but text", secret: "nonsense", reasonGiven: true},
	}

	for _, target := range []struct {
		name  string
		agent *TestAgent
	}{
		{name: "server", agent: server},
		{name: "client", agent: client},
	} {
		send := func(t *testing.T, method, path, secret string, payload any) (int, string) {
			t.Helper()
			var body io.Reader
			if payload != nil {
				raw, err := json.Marshal(payload)
				must.NoError(t, err)
				body = bytes.NewReader(raw)
			}
			req, err := http.NewRequestWithContext(t.Context(), method, target.agent.HTTPAddr()+path, body)
			must.NoError(t, err)
			if secret != "" {
				req.Header.Set("X-Nomad-Token", secret)
			}
			resp, err := http.DefaultClient.Do(req)
			must.NoError(t, err)
			defer resp.Body.Close()
			answer, err := io.ReadAll(resp.Body)
			must.NoError(t, err)
			return resp.StatusCode, string(answer)
		}

		jobID := "from-" + target.name
		job := MockJob()
		job.ID = pointer.Of(jobID)
		variable := func(path string) (string, any, func() bool) {
			return "/v1/var/" + path, map[string]any{"Items": map[string]string{"k": "v"}}, func() bool {
				v, err := state.GetVariable(nil, "default", path)
				must.NoError(t, err)
				return v != nil
			}
		}
		openPath, openItems, openDone := variable("open/" + target.name)
		closedPath, closedItems, closedDone := variable("closed/" + target.name)

		must.NoError(t, server.RPC("Node.UpdateEligibility", &structs.NodeUpdateEligibilityRequest{
			NodeID:       nodeID,
			Eligibility:  structs.NodeSchedulingEligible,
			WriteRequest: structs.WriteRequest{Region: "global", AuthToken: server.RootToken.SecretID},
		}, &structs.NodeEligibilityUpdateResponse{}))

		requests := []struct {
			name    string
			method  string
			path    string
			payload any
			// done tells whether a request that writes has changed anything.
			done func() bool
			// resolves is whether the endpoint resolves the token itself.
			resolves bool
			// closed is whether the right token is refused as well.
			closed bool
		}{
			{name: "read a job", method: http.MethodGet, path: "/v1/job/stored"},
			{
				name: "register a job", method: http.MethodPut, path: "/v1/jobs",
				payload: map[string]any{"Job": job},
				done: func() bool {
					job, err := state.JobByID(nil, "default", jobID)
					must.NoError(t, err)
					return job != nil
				},
			},
			{
				name: "make a node ineligible", method: http.MethodPut,
				path:    "/v1/node/" + nodeID + "/eligibility",
				payload: map[string]any{"Eligibility": structs.NodeSchedulingIneligible},
				done: func() bool {
					node, err := state.NodeByID(nil, nodeID)
					must.NoError(t, err)
					return node.SchedulingEligibility == structs.NodeSchedulingIneligible
				},
			},
			{name: "write an open variable", method: http.MethodPut, path: openPath, payload: openItems, done: openDone},
			{name: "write a closed variable", method: http.MethodPut, path: closedPath, payload: closedItems, done: closedDone, closed: true},
			{name: "read the agent", method: http.MethodGet, path: "/v1/agent/self", resolves: true},
			{name: "read the load of the node", method: http.MethodGet, path: "/v1/client/stats?node_id=" + nodeID, resolves: true},
			{
				name: "change the metadata of the node", method: http.MethodPost,
				path:     "/v1/client/metadata?node_id=" + nodeID,
				payload:  map[string]any{"Meta": map[string]string{jobID: "yes"}},
				resolves: true,
				done: func() bool {
					return client.Agent.Client().Node().Meta[jobID] == "yes"
				},
			},
		}

		for _, r := range requests {
			t.Run(target.name+"/"+r.name, func(t *testing.T) {
				for _, caller := range callers {
					t.Run(caller.name, func(t *testing.T) {
						code, answer := send(t, r.method, r.path, caller.secret, r.payload)
						if r.resolves && caller.reasonGiven {
							must.GreaterEq(t, http.StatusBadRequest, code, must.Sprintf("answer: %s", answer))
						} else {
							must.Eq(t, http.StatusForbidden, code, must.Sprintf("answer: %s", answer))
							must.SliceContains(t, []string{
								structs.ErrPermissionDenied.Error(), structs.ErrTokenNotFound.Error(),
							}, answer)
						}
						if r.done != nil {
							must.False(t, r.done(), must.Sprint("a refused request changed the state"))
						}
					})
				}

				t.Run("right token", func(t *testing.T) {
					code, answer := send(t, r.method, r.path, right.SecretID, r.payload)
					if r.closed {
						must.Eq(t, http.StatusForbidden, code, must.Sprintf("answer: %s", answer))
						must.False(t, r.done())
						return
					}
					must.Eq(t, http.StatusOK, code, must.Sprintf("answer: %s", answer))
					if r.done != nil {
						must.True(t, r.done(), must.Sprintf("nothing changed, answer: %s", answer))
					}
				})
			})
		}
	}
}
