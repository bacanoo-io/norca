// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// A null in a list of a job is refused with the place where it is, before
// anything reads the entries.
func TestHTTP_Job_NullEntries(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, nil, func(s *TestAgent) {
		handlers := map[string]func(http.ResponseWriter, *http.Request) (any, error){
			"/v1/jobs":         s.Server.JobsRequest,
			"/v1/job/web":      s.Server.JobSpecificRequest,
			"/v1/job/web/plan": s.Server.JobSpecificRequest,
			"/v1/validate/job": s.Server.ValidateJobRequest,
		}
		for path, handler := range handlers {
			for job, place := range map[string]string{
				`{"ID":"web","TaskGroups":[null]}`:                                 "TaskGroups[0]",
				`{"ID":"web","Type":"system","TaskGroups":[null]}`:                 "TaskGroups[0]",
				`{"ID":"web","TaskGroups":[{"Name":"a","Tasks":[null]}]}`:          "TaskGroups[0].Tasks[0]",
				`{"ID":"web","TaskGroups":[{"Name":"a","Volumes":{"data":null}}]}`: "TaskGroups[0].Volumes",
				`{"ID":"web","Constraints":[null]}`:                                "Constraints[0]",
			} {
				req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(`{"Job":`+job+`}`))
				_, err := handler(httptest.NewRecorder(), req)
				var coded HTTPCodedError
				must.True(t, errors.As(err, &coded), must.Sprint(path, job, err))
				must.Eq(t, http.StatusBadRequest, coded.Code())
				must.ErrorContains(t, err, "invalid job: empty entry: "+place)
			}
		}
	})
}

func TestReleaseRequestFromBody_NullEntriesOfJob(t *testing.T) {
	ci.Parallel(t)

	var body releaseApplyBody
	must.NoError(t, json.Unmarshal([]byte(`{"Resources":[{"Type":"job","Job":{"ID":"web","TaskGroups":[null]}}]}`), &body))
	_, err := releaseRequestFromBody("app", &body, "default")
	must.EqError(t, err, "invalid job: empty entry: TaskGroups[0]")
}
