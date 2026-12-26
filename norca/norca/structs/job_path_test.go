// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestJob_Validate_IDEndsInAction(t *testing.T) {
	ci.Parallel(t)

	for _, action := range JobPathActions {
		job := testJob()
		job.ID = "db/" + action
		must.ErrorContains(t, job.Validate(), `Job ID ends in "/`+action+`"`)
	}
	for _, id := range []string{"scale", "db-scale", "scale/db", "db/scaler", "db/periodic", "db/force", "db/periodic-1700000000", "db/dispatch-1700000000-ab"} {
		job := testJob()
		job.ID = id
		must.NoError(t, job.Validate(), must.Sprint(id))
	}
}
