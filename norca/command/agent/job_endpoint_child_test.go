// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A launch of a periodic job that is sent back as the API shows it, as the web UI does to start
// it, stays a launch of its parent. The body has the parent, but not for the servers.
func TestHTTP_JobUpdate_LaunchKeepsParent(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		write := structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace}
		parent := mock.PeriodicJob()
		must.NoError(t, s.Agent.RPC("Job.Register", &structs.JobRegisterRequest{Job: parent, WriteRequest: write}, &structs.JobRegisterResponse{}))
		must.NoError(t, s.Agent.RPC("Periodic.Force", &structs.PeriodicForceRequest{JobID: parent.ID, WriteRequest: write}, &structs.PeriodicForceResponse{}))
		state := s.server.State()
		launch := func() *structs.Job {
			iter, err := state.JobsByIDPrefix(nil, parent.Namespace, parent.ID+structs.PeriodicLaunchSuffix)
			must.NoError(t, err)
			raw := iter.Next()
			must.NotNil(t, raw)
			return raw.(*structs.Job)
		}
		id, version := launch().ID, launch().Version

		req, err := http.NewRequest(http.MethodGet, "/v1/job/"+id, nil)
		must.NoError(t, err)
		shown, err := s.Server.JobSpecificRequest(httptest.NewRecorder(), req)
		must.NoError(t, err)
		body, err := json.Marshal(shown)
		must.NoError(t, err)
		var definition map[string]any
		must.NoError(t, json.Unmarshal(body, &definition))
		definition["Priority"] = 60

		req, err = http.NewRequest(http.MethodPost, "/v1/job/"+id+"/plan", encodeReq(map[string]any{"Job": definition, "Diff": true}))
		must.NoError(t, err)
		planned, err := s.Server.JobSpecificRequest(httptest.NewRecorder(), req)
		must.NoError(t, err)
		for _, field := range planned.(structs.JobPlanResponse).Diff.Fields {
			must.NotEq(t, "ParentID", field.Name)
		}

		req, err = http.NewRequest(http.MethodPost, "/v1/job/"+id, encodeReq(map[string]any{"Job": definition}))
		must.NoError(t, err)
		_, err = s.Server.JobSpecificRequest(httptest.NewRecorder(), req)
		must.NoError(t, err)
		must.Eq(t, version+1, launch().Version)
		must.Eq(t, parent.ID, launch().ParentID)
	})
}
