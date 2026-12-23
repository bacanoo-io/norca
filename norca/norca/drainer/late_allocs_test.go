// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"context"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// TestDrainingJobWatcher_RegisterDuringPass: a job is registered again, for an allocation
// that came late, while a pass runs that did not see it. The pass finds the job done, and
// the job has to stay.
func TestDrainingJobWatcher_RegisterDuringPass(t *testing.T) {
	ci.Parallel(t)
	w := &drainingJobWatcher{ctx: context.Background(), logger: testlog.HCLogger(t), jobs: map[structs.NamespacedID]struct{}{}}
	w.queryCtx, w.queryCancel = context.WithCancel(w.ctx)
	job := structs.NamespacedID{Namespace: "default", ID: "job"}

	w.RegisterJobs([]structs.NamespacedID{job})
	pass := w.getQueryCtx()
	w.RegisterJobs([]structs.NamespacedID{job})
	must.Error(t, pass.Err(), must.Sprint("the next pass has to start again"))
	w.deregisterJob(pass, job.ID, job.Namespace)
	must.MapContainsKey(t, w.drainingJobs(), job)

	w.deregisterJob(w.getQueryCtx(), job.ID, job.Namespace)
	must.MapEmpty(t, w.drainingJobs())
}

// TestDrainingNode_LateJobs: each allocation that comes brings its job once, also when it
// has ended before the first look. System jobs and plugins hold up no drain.
func TestDrainingNode_LateJobs(t *testing.T) {
	ci.Parallel(t)
	alloc := func(kind, status string) *structs.Allocation {
		a := mock.Alloc()
		a.Job.ID = a.ID
		a.JobID, a.Job.Type, a.ClientStatus = a.Job.ID, kind, status
		return a
	}
	first := alloc(structs.JobTypeService, structs.AllocClientStatusRunning)
	ended := alloc(structs.JobTypeBatch, structs.AllocClientStatusComplete)
	system := alloc(structs.JobTypeSystem, structs.AllocClientStatusRunning)
	plugin := alloc(structs.JobTypeService, structs.AllocClientStatusRunning)
	plugin.Job.TaskGroups[0].Tasks[0].CSIPluginConfig = &structs.TaskCSIPluginConfig{ID: "csi"}

	n := NewDrainingNode(mock.Node(), nil)
	must.Eq(t, []structs.NamespacedID{first.JobNamespacedID()}, n.LateJobs([]*structs.Allocation{first}))
	all := []*structs.Allocation{first, ended, system, plugin}
	must.Eq(t, []structs.NamespacedID{ended.JobNamespacedID()}, n.LateJobs(all))
	must.SliceEmpty(t, n.LateJobs(all))
}
