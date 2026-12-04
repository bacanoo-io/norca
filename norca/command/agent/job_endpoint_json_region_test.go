// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// jobBodyWithMultiregion returns the JSON body of a job registration whose
// job has no region and carries a "Multiregion" object, as a job file of
// the time before multi-region jobs were removed would have been sent.
func jobBodyWithMultiregion(t *testing.T, job *api.Job) []byte {
	t.Helper()
	raw, err := json.Marshal(api.JobRegisterRequest{Job: job})
	must.NoError(t, err)

	var body map[string]any
	must.NoError(t, json.Unmarshal(raw, &body))
	jobMap := body["Job"].(map[string]any)
	delete(jobMap, "Region")
	jobMap["Multiregion"] = map[string]any{
		"Strategy": map[string]any{"MaxParallel": 1, "OnFailure": "fail_all"},
		"Regions": []any{
			map[string]any{"Name": "west", "Count": 3, "Datacenters": []string{"west-1"}},
			map[string]any{"Name": "east", "Count": 1},
		},
	}
	out, err := json.Marshal(body)
	must.NoError(t, err)
	return out
}

// TestHTTP_JobRegister_MultiregionFieldDropped pins what the JSON API does
// with a "Multiregion" field now that a job runs in one region: the field is
// dropped like any unknown field, and the job is registered as an ordinary
// job in the region of the request (here the agent's region), for both
// PUT /v1/jobs and PUT /v1/job/<id>.
func TestHTTP_JobRegister_MultiregionFieldDropped(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, func(c *Config) { c.Region = "eu-1" }, func(s *TestAgent) {
		for _, tc := range []struct {
			name, path string
			handler    func(http.ResponseWriter, *http.Request) (any, error)
		}{
			{"jobs", "/v1/jobs", s.Server.JobsRequest},
			{"job", "/v1/job/", s.Server.JobSpecificRequest},
		} {
			t.Run(tc.name, func(t *testing.T) {
				job := MockJob()
				job.ID = pointer.Of("mr-" + tc.name)
				job.Name = job.ID
				count := *job.TaskGroups[0].Count

				path := tc.path
				if strings.HasSuffix(path, "/") {
					path += *job.ID
				}
				req, err := http.NewRequest(http.MethodPut, path, bytes.NewReader(jobBodyWithMultiregion(t, job)))
				must.NoError(t, err)
				respW := httptest.NewRecorder()
				obj, err := tc.handler(respW, req)
				must.NoError(t, err)
				must.NotEq(t, "", obj.(structs.JobRegisterResponse).EvalID)

				getReq := structs.JobSpecificRequest{
					JobID: *job.ID,
					QueryOptions: structs.QueryOptions{
						Region:    "eu-1",
						Namespace: structs.DefaultNamespace,
					},
				}
				var getResp structs.SingleJobResponse
				must.NoError(t, s.Agent.RPC("Job.GetJob", &getReq, &getResp))
				must.NotNil(t, getResp.Job)
				must.Eq(t, "eu-1", getResp.Job.Region)
				must.Eq(t, count, getResp.Job.TaskGroups[0].Count)

				stored, err := json.Marshal(getResp.Job)
				must.NoError(t, err)
				must.StrNotContains(t, string(stored), "Multiregion")
			})
		}
	})
}
