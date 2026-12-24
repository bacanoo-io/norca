// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/jobspec2"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// batchJobFile is a batch job with the settings of its work.
const batchJobFile = `
job "invoices" {
  type = "batch"
  group "send" {
    count       = 3
    preemptible = false
    reschedule {
      interrupted = "fail"
    }
    task "main" {
      driver         = "docker"
      kill_exit_done = true
    }
  }
}`

// The settings of batch work come from the job file to the servers.
func TestJobs_BatchSettings(t *testing.T) {
	ci.Parallel(t)
	job, err := jobspec2.Parse("", strings.NewReader(batchJobFile))
	must.NoError(t, err)
	stored := apiJobToStructs(t, job)
	must.True(t, stored.TaskGroups[0].Tasks[0].KillExitDone)
	must.Eq(t, pointer.Of(false), stored.TaskGroups[0].Preemptible)
	must.Eq(t, structs.RescheduleInterruptedFail, stored.TaskGroups[0].ReschedulePolicy.Interrupted)

	job, err = jobspec2.Parse("", strings.NewReader(`job "plain" {
  type = "batch"
  group "g" {
    task "main" { driver = "docker" }
  }
}`))
	must.NoError(t, err)
	stored = apiJobToStructs(t, job)
	must.False(t, stored.TaskGroups[0].Tasks[0].KillExitDone)
	must.Eq(t, pointer.Of(true), stored.TaskGroups[0].Preemptible)
	must.Eq(t, structs.RescheduleInterruptedRerun, stored.TaskGroups[0].ReschedulePolicy.Interrupted)
}

// apiJobToStructs converts the job as a registration does.
func apiJobToStructs(t *testing.T, job *api.Job) *structs.Job {
	t.Helper()
	job.Datacenters, job.Region = []string{"dc1"}, pointer.Of("global")
	return ApiJobToStructJob(job)
}
