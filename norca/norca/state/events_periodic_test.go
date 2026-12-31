// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestStateStore_SkipPeriodicLaunch: a skipped launch is the last one of its job, and an
// event tells it. An older one and one of a job that is gone change nothing.
func TestStateStore_SkipPeriodicLaunch(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	job := mock.PeriodicJob()
	must.NoError(t, s.UpsertJob(structs.JobRegisterRequestType, 10, nil, job))
	hour := time.Now().Truncate(time.Hour)
	must.NoError(t, s.UpsertPeriodicLaunch(11, &structs.PeriodicLaunch{ID: job.ID, Namespace: job.Namespace, Launch: hour}))

	skip := func(index uint64, jobID string, launch time.Time, reason string) {
		must.NoError(t, s.SkipPeriodicLaunch(structs.PeriodicLaunchSkipRequestType, index, &structs.PeriodicLaunchSkipRequest{
			JobID: jobID, Launch: launch, Reason: reason, WriteRequest: structs.WriteRequest{Namespace: job.Namespace}}))
	}
	last := func() *structs.PeriodicLaunch {
		launch, err := s.PeriodicLaunchByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		return launch
	}
	skip(12, job.ID, hour, "late")
	skip(13, job.ID, hour.Add(-time.Hour), "late")
	must.Eq(t, 11, last().ModifyIndex)
	next := hour.Add(time.Hour)
	skip(14, job.ID, next, "its image is blocked")
	must.Eq(t, &structs.PeriodicLaunch{ID: job.ID, Namespace: job.Namespace, Launch: next, SkipReason: "its image is blocked", CreateIndex: 11, ModifyIndex: 14}, last())

	events := WaitForEvents(t, s, 11, 1, time.Second)
	must.Len(t, 1, events)
	must.Eq(t, structs.TopicJob, events[0].Topic)
	must.Eq(t, structs.TypePeriodicLaunchSkipped, events[0].Type)
	must.Eq(t, job.ID, events[0].Key)
	must.Eq(t, job.Namespace, events[0].Namespace)
	must.Eq(t, 14, events[0].Index)
	payload := events[0].Payload.(*structs.JobEvent)
	must.Eq(t, job.ID, payload.Job.ID)
	must.Eq(t, next, *payload.SkippedLaunch)
	must.Eq(t, "its image is blocked", payload.SkipReason)

	// The reason is that of the last launch alone.
	skip(16, job.ID, next.Add(time.Hour), "")
	must.Eq(t, "", last().SkipReason)

	skip(17, "gone", next, "")
	launch, err := s.PeriodicLaunchByID(nil, job.Namespace, "gone")
	must.NoError(t, err)
	must.Nil(t, launch)
}
