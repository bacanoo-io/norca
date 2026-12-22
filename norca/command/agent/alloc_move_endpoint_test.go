// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestHTTP_AllocMove(t *testing.T) {
	ci.Parallel(t)

	// Without schedulers the allocation keeps running after the move.
	// The two mock nodes are the only ones.
	noSchedulers := func(c *Config) {
		c.Server.NumSchedulers = pointer.Of(0)
		c.Client.Enabled = false
	}
	httpTest(t, noSchedulers, func(s *TestAgent) {
		store := s.Agent.server.State()
		nodes := []*structs.Node{mock.Node(), mock.Node()}
		for i, n := range nodes {
			must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, uint64(1000+i), n))
		}
		job := mock.Job()
		job.TaskGroups[0].Count = 1
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1002, nil, job))
		alloc := mock.Alloc()
		alloc.Job, alloc.JobID = job, job.ID
		alloc.TaskGroup = job.TaskGroups[0].Name
		alloc.NodeID = nodes[0].ID
		alloc.ClientStatus = structs.AllocClientStatusRunning
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1003, []*structs.Allocation{alloc}))

		path := "/v1/allocation/" + alloc.ID + "/move"
		do := func(method, path, body string) (*http.Response, *api.AllocMoveResult) {
			t.Helper()
			req, err := http.NewRequest(method, s.HTTPAddr()+path, strings.NewReader(body))
			must.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			must.NoError(t, err)
			defer resp.Body.Close()
			var res *api.AllocMoveResult
			if resp.StatusCode == http.StatusOK {
				must.NoError(t, json.NewDecoder(resp.Body).Decode(&res))
				must.NotNil(t, res)
			}
			return resp, res
		}
		marked := func() bool {
			t.Helper()
			a, err := store.AllocByID(nil, alloc.ID)
			must.NoError(t, err)
			return a.DesiredTransition.ShouldMigrate()
		}

		for _, tc := range []struct {
			name, method, path, body string
			status                   int
		}{
			{"GET", http.MethodGet, path, "", http.StatusMethodNotAllowed},
			{"DELETE", http.MethodDelete, path, "", http.StatusMethodNotAllowed},
			{"no body", http.MethodPut, path, "", http.StatusBadRequest},
			{"unknown key", http.MethodPut, path, `{"dry_run": true}`, http.StatusBadRequest},
			{"no JSON", http.MethodPut, path, "node", http.StatusBadRequest},
			{"another allocation in the body", http.MethodPut, path, `{"AllocID": "` + uuid.Generate() + `"}`, http.StatusBadRequest},
			{"two targets", http.MethodPut, path, `{"NodeID": "` + nodes[1].ID + `", "Datacenter": "dc1"}`, http.StatusBadRequest},
			{"unknown allocation", http.MethodPut, "/v1/allocation/" + uuid.Generate() + "/move", "{}", http.StatusNotFound},
			{"unknown node", http.MethodPut, path, `{"NodeID": "` + uuid.Generate() + `"}`, http.StatusNotFound},
			{"longer path", http.MethodPut, path + "/x", "{}", http.StatusNotFound},
		} {
			resp, _ := do(tc.method, tc.path, tc.body)
			must.Eq(t, tc.status, resp.StatusCode, must.Sprint(tc.name))
		}

		// The unknown key is named: a dry run that is spelled wrong moves nothing.
		_, err := s.Client().Raw().Write(path, map[string]any{"NodeID": nodes[1].ID, "dry_run": true}, nil, nil)
		must.ErrorContains(t, err, `"dry_run"`)
		must.False(t, marked())

		// A refusal is a 200.
		resp, res := do(http.MethodPut, path, `{"NodeID": "`+nodes[0].ID+`"}`)
		must.Eq(t, http.StatusOK, resp.StatusCode)
		must.Eq(t, "same_node", res.RefusalKind)
		must.NotEq(t, "", res.Refusal)
		must.False(t, res.Moved)

		// A dry run writes nothing.
		resp, res = do(http.MethodPost, path, `{"DryRun": true, "Force": true}`)
		must.Eq(t, http.StatusOK, resp.StatusCode)
		must.Eq(t, "", res.Refusal)
		must.True(t, res.DryRun)
		must.Eq(t, nodes[1].ID, res.TargetNodeID)
		must.False(t, marked())

		// The move, with the ID of the path in the body.
		resp, res = do(http.MethodPost, path, `{"AllocID": "`+alloc.ID+`", "NodeID": "`+nodes[1].ID+`"}`)
		must.Eq(t, http.StatusOK, resp.StatusCode)
		must.Eq(t, "", res.Refusal)
		must.True(t, res.Moved)
		must.NotEq(t, "", res.EvalID)
		must.Eq(t, nodes[1].ID, res.HintNodeID)
		must.NotEq(t, "", resp.Header.Get("X-Nomad-Index"))
		must.True(t, marked())
	})
}

// TestHTTP_AllocMove_ACL checks that the token of the request reaches the
// servers.
func TestHTTP_AllocMove_ACL(t *testing.T) {
	ci.Parallel(t)

	httpACLTest(t, nil, func(s *TestAgent) {
		store := s.Agent.server.State()
		alloc := mock.Alloc()
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1000, []*structs.Allocation{alloc}))

		client := s.Client()
		_, _, err := client.Allocations().Move(alloc.ID, nil, nil)
		must.ErrorContains(t, err, "403")
		_, _, err = client.Allocations().Move(alloc.ID, nil, &api.WriteOptions{AuthToken: s.RootToken.SecretID})
		must.NoError(t, err)
	})
}
