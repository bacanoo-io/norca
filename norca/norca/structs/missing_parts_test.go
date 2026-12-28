// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
)

// An allocation can have lost its job, and a job can have lost the group of an allocation.
func TestAllocation_WithoutJobOrGroup(t *testing.T) {
	ci.Parallel(t)

	now := time.Unix(1000, 0)
	for name, job := range map[string]*Job{
		"no job":   nil,
		"no group": {Type: JobTypeBatch, Version: 3, TaskGroups: []*TaskGroup{{Name: "other"}}},
	} {
		t.Run(name, func(t *testing.T) {
			alloc := &Allocation{ID: "alloc", JobID: "job", TaskGroup: "web", Job: job}

			stub := alloc.Stub(nil)
			must.Eq(t, "job", stub.JobID)
			if job == nil {
				must.Eq(t, "", stub.JobType)
			} else {
				must.Eq(t, JobTypeBatch, stub.JobType)
				must.Eq(t, 3, stub.JobVersion)
			}
			must.Eq(t, now, alloc.DisconnectTimeout(now))
			must.Eq(t, "", alloc.ServiceProviderNamespace())
			must.Eq(t, "", alloc.ConsulNamespace())

			update := &Allocation{TaskGroup: "web", Job: &Job{TaskGroups: []*TaskGroup{{Name: "web"}}}}
			must.Nil(t, alloc.ClientStopAfter(update))
		})
	}
}

// An update that does not say the job says nothing of its times.
func TestAllocation_ClientStopAfter_UpdateWithoutJob(t *testing.T) {
	ci.Parallel(t)

	alloc := &Allocation{
		TaskGroup:  "web",
		ClientStop: &ClientStopTimes{After: time.Hour, Stop: time.Minute},
		Job: &Job{TaskGroups: []*TaskGroup{{
			Name: "web", StopAfterClientDisconnect: pointer.Of(time.Minute),
		}}},
	}
	must.Eq(t, alloc.ClientStop, alloc.ClientStopAfter(&Allocation{TaskGroup: "web"}))
}

func TestEqual_Nil(t *testing.T) {
	ci.Parallel(t)

	must.True(t, (*Constraint)(nil).Equal(nil))
	must.False(t, (*Constraint)(nil).Equal(new(Constraint)))
	must.False(t, new(Constraint).Equal(nil))

	must.True(t, (*TaskState)(nil).Equal(nil))
	must.False(t, (*TaskState)(nil).Equal(new(TaskState)))
	must.False(t, new(TaskState).Equal(nil))

	must.True(t, (*CSIInfo)(nil).Equal(nil))
	must.False(t, (*CSIInfo)(nil).Equal(new(CSIInfo)))
	must.False(t, new(CSIInfo).Equal(nil))
}

func TestPlan_GoString_ShortIDs(t *testing.T) {
	ci.Parallel(t)

	plan := &Plan{
		EvalID:            "e",
		Job:               &Job{ID: "web"},
		Deployment:        &Deployment{ID: "d"},
		NodeUpdate:        map[string][]*Allocation{"n1": {{ID: "a1"}}},
		NodeAllocation:    map[string][]*Allocation{"n2": {{ID: "a2-0123456789", Name: "web[0]", DesiredStatus: "run"}}},
		NodePreemptions:   map[string][]*Allocation{"n3": {{ID: "a3", Name: "db[0]", DesiredStatus: "evict"}}},
		DeploymentUpdates: []*DeploymentStatusUpdate{{DeploymentID: "d", Status: "failed"}},
		Annotations:       &PlanAnnotations{PreemptedAllocs: []*AllocListStub{{ID: "a3"}}},
	}
	must.Eq(t, "(eval e, job web, deploy d, NodeUpdates: (node[n1] (a1 stop/evict)), "+
		"NodeAllocations: (node[n2] (a2-01234 web[0] run)), NodePreemptions: (node[n3] (a3 db[0] evict)), "+
		"DeploymentUpdates: (d failed), Annotations: (preempt a3))", plan.GoString())
}
