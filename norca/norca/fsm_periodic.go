// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"time"

	"github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A new leader makes up for a launch of a periodic job that was missed while there was no
// leader. It takes the first one after the last launch in the state by the schedule of
// the job. So that is not only the time of a launch, but any time up to which the job has
// missed none: that of its registration, of its start after a stop, of a change of its
// schedule, and of a launch that was skipped.

// noteScheduleStart notes the time of the registration as the last launch of a periodic
// job if its present schedule begins with it. existing is the job before.
func (n *nomadFSM) noteScheduleStart(existing, job *structs.Job, namespace string, index uint64) error {
	if !job.IsPeriodicActive() {
		return nil
	}
	last, err := n.state.PeriodicLaunchByID(nil, namespace, job.ID)
	if err != nil {
		n.logger.Error("PeriodicLaunchByID failed", "error", err)
		return err
	}
	// The time is that of the entry: a server that starts again applies it later
	start := time.Unix(0, job.SubmitTime)
	if last != nil {
		goesOn := existing != nil && existing.IsPeriodicActive() && existing.Periodic.SameSchedule(job.Periodic)
		if goesOn || !start.After(last.Launch) {
			return nil
		}
	}
	launch := &structs.PeriodicLaunch{ID: job.ID, Namespace: namespace, Launch: start}
	if err := n.state.UpsertPeriodicLaunch(index, launch); err != nil {
		n.logger.Error("UpsertPeriodicLaunch failed", "error", err)
		return err
	}
	return nil
}

// applyPeriodicLaunchSkip notes a launch that was skipped.
func (n *nomadFSM) applyPeriodicLaunchSkip(msgType structs.MessageType, buf []byte, index uint64) interface{} {
	defer metrics.MeasureSince([]string{"server", "fsm", "periodic_launch_skip"}, time.Now())

	var req structs.PeriodicLaunchSkipRequest
	if err := structs.Decode(buf, &req); err != nil {
		panic(fmt.Errorf("failed to decode request: %v", err))
	}
	if err := n.state.SkipPeriodicLaunch(msgType, index, &req); err != nil {
		n.logger.Error("SkipPeriodicLaunch failed", "job_id", req.JobID, "namespace", req.Namespace, "error", err)
		return err
	}
	return nil
}
