// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	memdb "github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
)

// TestEventsFromChanges_JobVersionOnly checks that a transaction that writes
// a job version without the job publishes a JobVersionUpdated event of that
// version, never the transaction's type, which a job event carries: a
// deployment of an older version that succeeds marks that version stable in
// the history alone. A registration, which writes the job and its version,
// publishes one Job event.
func TestEventsFromChanges_JobVersionOnly(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	job := mock.Job()
	must.NoError(t, s.UpsertJob(structs.JobRegisterRequestType, 1000, nil, job.Copy()))
	register := eventsAt(eventsFrom(t, s, job.Namespace, 1000, 1), 1000)
	must.Len(t, 1, register)
	must.Eq(t, structs.TypeJobRegistered, register[0].Type)

	job.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 1001, nil, job.Copy()))

	d := mock.Deployment()
	d.Namespace, d.JobID, d.JobVersion = job.Namespace, job.ID, 0
	must.NoError(t, s.UpsertDeployment(1002, d))
	must.NoError(t, s.UpdateDeploymentStatus(structs.DeploymentStatusUpdateRequestType, 1003,
		&structs.DeploymentStatusUpdateRequest{DeploymentUpdate: &structs.DeploymentStatusUpdate{
			DeploymentID: d.ID, Status: structs.DeploymentStatusSuccessful,
		}}))

	var jobEvents []structs.Event
	for _, e := range eventsAt(eventsFrom(t, s, job.Namespace, 1003, 2), 1003) {
		if e.Topic == structs.TopicJob {
			jobEvents = append(jobEvents, e)
		}
	}
	must.Len(t, 1, jobEvents)
	e := jobEvents[0]
	must.Eq(t, structs.TypeJobVersionUpdated, e.Type)
	must.Eq(t, job.ID, e.Key)
	payload, ok := e.Payload.(*structs.JobEvent)
	must.True(t, ok)
	must.Eq(t, uint64(0), payload.Job.Version)
	must.True(t, payload.Job.Stable)

	stored, err := s.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(1), stored.Version)
}

// TestEventsFromChanges_JobVersionsOfOneTransaction checks that two versions
// of a job written without the job in one transaction are two
// JobVersionUpdated events, beside the event of the job.
func TestEventsFromChanges_JobVersionsOfOneTransaction(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	version := func(v uint64) *structs.Job {
		j := mock.Job()
		j.ID, j.Version = "web", v
		return j
	}
	out := eventsFromChanges(s.db.ReadTxn(), Changes{
		Index:   100,
		MsgType: structs.DeploymentStatusUpdateRequestType,
		Changes: memdb.Changes{
			{Table: "jobs", Before: version(2), After: version(2)},
			{Table: "job_version", Before: version(2), After: version(2)},
			{Table: "job_version", Before: version(0), After: version(0)},
			{Table: "job_version", Before: version(1), After: version(1)},
		},
	})
	must.Len(t, 3, out.Events)
	types := map[uint64]string{}
	for _, e := range out.Events {
		must.Eq(t, structs.TopicJob, e.Topic)
		must.Eq(t, uint64(100), e.Index)
		types[e.Payload.(*structs.JobEvent).Job.Version] = e.Type
	}
	must.Eq(t, map[uint64]string{
		2: structs.TypeDeploymentUpdate,
		0: structs.TypeJobVersionUpdated,
		1: structs.TypeJobVersionUpdated,
	}, types)
}
