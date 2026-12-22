// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// TestAllocations_Move moves an allocation of a test agent, which has only one
// node: the move is refused, and a refusal is no error.
func TestAllocations_Move(t *testing.T) {
	testutil.RequireRoot(t)
	testutil.Parallel(t)

	c, s := makeClient(t, nil, func(c *testutil.TestServerConfig) { c.DevMode = true })
	defer s.Stop()
	node := oneNodeFromNodeList(t, c.Nodes())

	_, wm, err := c.Jobs().Register(testJob(), nil)
	must.NoError(t, err)
	allocs, _, err := c.Allocations().List(&QueryOptions{WaitIndex: wm.LastIndex})
	must.NoError(t, err)
	must.Len(t, 1, allocs)
	id := allocs[0].ID

	res, wm, err := c.Allocations().Move(id, &AllocMoveOptions{NodeID: node.ID}, nil)
	must.NoError(t, err)
	assertWriteMeta(t, wm)
	must.Eq(t, "same_node", res.RefusalKind)
	must.StrContains(t, res.Refusal, "runs on node")
	must.False(t, res.Moved)
	must.Eq(t, "", res.EvalID)
	must.Eq(t, id, res.AllocID)
	must.Eq(t, allocs[0].JobID, res.JobID)
	must.Eq(t, node.ID, res.NodeID)
	must.Eq(t, node.ID, res.TargetNodeID)
	must.Eq(t, "anonymous", res.RequestedBy)

	// Without options: no other node.
	res, _, err = c.Allocations().Move(id, nil, nil)
	must.NoError(t, err)
	must.Eq(t, "no_fit", res.RefusalKind)
	must.False(t, res.DryRun)
	res, _, err = c.Allocations().Move(id, &AllocMoveOptions{DryRun: true}, nil)
	must.NoError(t, err)
	must.True(t, res.DryRun)

	for _, tc := range []struct {
		name, id string
		opts     *AllocMoveOptions
		status   int
	}{
		{"unknown allocation", "00000000-0000-0000-0000-000000000000", nil, http.StatusNotFound},
		{"unknown node", id, &AllocMoveOptions{NodeID: "00000000-0000-0000-0000-000000000000"}, http.StatusNotFound},
		{"two targets", id, &AllocMoveOptions{NodeID: node.ID, Datacenter: "dc1"}, http.StatusBadRequest},
	} {
		res, _, err := c.Allocations().Move(tc.id, tc.opts, nil)
		must.Nil(t, res, must.Sprint(tc.name))
		var respErr UnexpectedResponseError
		must.True(t, errors.As(err, &respErr), must.Sprint(tc.name, err))
		must.Eq(t, tc.status, respErr.StatusCode(), must.Sprint(tc.name))
	}
}

// TestAllocations_Move_Request checks the request and the whole answer.
func TestAllocations_Move_Request(t *testing.T) {
	testutil.Parallel(t)

	want := &AllocMoveResult{
		AllocID: "a1", Namespace: "team", JobID: "web", Group: "g",
		NodeID: "n1", NodeName: "n-1", Datacenter: "dc1",
		TargetNodeID: "n2", TargetNodeName: "n-2", TargetDatacenter: "dc2",
		HintDatacenter: "dc2",
		Scored:         true, ScoreBefore: 0.5, ScoreAfter: -0.25,
		Forced: true, Moved: true, Warnings: []string{"w"}, Unchecked: []string{"u"},
		RequestedBy: "me", EvalID: "e1",
	}
	bodies := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method != http.MethodPut || r.URL.EscapedPath() != "/v1/allocation/a%2F1/move" ||
			json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, r.Method+" "+r.URL.String(), http.StatusBadRequest)
			return
		}
		body["namespace"] = r.URL.Query().Get("namespace")
		bodies <- body
		w.Header().Set("X-Nomad-Index", "42")
		_ = json.NewEncoder(w).Encode(want)
	}))
	defer srv.Close()
	c, err := NewClient(&Config{Address: srv.URL})
	must.NoError(t, err)

	res, wm, err := c.Allocations().Move("a/1",
		&AllocMoveOptions{NodeID: "n2", Datacenter: "dc2", DryRun: true, Force: true}, &WriteOptions{Namespace: "team"})
	must.NoError(t, err)
	must.Eq(t, want, res)
	must.Eq(t, 42, wm.LastIndex)
	must.Eq(t, map[string]any{
		"NodeID": "n2", "Datacenter": "dc2", "DryRun": true, "Force": true, "namespace": "team",
	}, <-bodies)

	_, _, err = c.Allocations().Move("a/1", nil, nil)
	must.NoError(t, err)
	must.Eq(t, map[string]any{
		"NodeID": "", "Datacenter": "", "DryRun": false, "Force": false, "namespace": "",
	}, <-bodies)
}
