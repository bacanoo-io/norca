// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// moveHarness stores the nodes n-1 to n-3 of dc1, e-1 and e-2 of dc2, and the
// job web, changed by mut, with the allocation a-1 on n-1. The job may run in
// both datacenters. It has a count of 1 and no deployments, unless mut changes
// that.
func moveHarness(t *testing.T, mut ...func(*structs.Job)) (*viewHarness, *structs.Job) {
	t.Helper()
	h := newViewHarness(t)
	h.addNodes("n", "default", "dc1", 3)
	h.addNodes("e", "default", "dc2", 2)
	job := h.addJob("web", append([]func(*structs.Job){func(j *structs.Job) {
		j.Datacenters = []string{"dc1", "dc2"}
		j.TaskGroups[0].Count = 1
		j.TaskGroups[0].Update = nil
	}}, mut...)...)
	h.addAlloc("a-1", "n-1", job)
	return h, job
}

// planMove plans the move of a-1 on a snapshot of the store.
func (h *viewHarness) planMove(mut ...func(*structs.AllocMoveRequest)) (*structs.AllocMoveResult, *structs.AllocMoveTarget, error) {
	h.t.Helper()
	req := &structs.AllocMoveRequest{AllocID: uid("a-1")}
	for _, m := range mut {
		m(req)
	}
	snap, err := h.store.Snapshot()
	must.NoError(h.t, err)
	return PlanAllocMove(hclog.NewNullLogger(), snap, req)
}

// mustMove asserts that the move of a-1 is accepted.
func (h *viewHarness) mustMove(mut ...func(*structs.AllocMoveRequest)) (*structs.AllocMoveResult, *structs.AllocMoveTarget) {
	h.t.Helper()
	res, target, err := h.planMove(mut...)
	must.NoError(h.t, err)
	must.Eq(h.t, "", res.RefusalKind, must.Sprint(res.Refusal))
	must.Eq(h.t, "", res.Refusal)
	must.NotNil(h.t, target)
	return res, target
}

// mustRefuseMove asserts that the move of a-1 is refused with the kind and a
// text that contains reason.
func (h *viewHarness) mustRefuseMove(kind SkipKind, reason string, mut ...func(*structs.AllocMoveRequest)) *structs.AllocMoveResult {
	h.t.Helper()
	res, target, err := h.planMove(mut...)
	must.NoError(h.t, err)
	must.Eq(h.t, string(kind), res.RefusalKind, must.Sprint(res.Refusal))
	must.StrContains(h.t, res.Refusal, reason)
	must.Nil(h.t, target)
	return res
}

// deployment stores a deployment of the version of job with the status.
func (h *viewHarness) deployment(job *structs.Job, status string, mut ...func(*structs.Deployment)) {
	h.t.Helper()
	d := mock.Deployment()
	d.JobID, d.Namespace, d.JobVersion, d.Status = job.ID, job.Namespace, job.Version, status
	d.JobCreateIndex = job.CreateIndex
	for _, m := range mut {
		m(d)
	}
	must.NoError(h.t, h.store.UpsertDeployment(h.next(), d))
}

// blocked stores a blocked evaluation of job that names the groups, and returns
// its ID.
func (h *viewHarness) blocked(job *structs.Job, groups ...string) string {
	h.t.Helper()
	e := mock.Eval()
	e.Namespace, e.JobID, e.Status = job.Namespace, job.ID, structs.EvalStatusBlocked
	e.FailedTGAllocs = map[string]*structs.AllocMetric{}
	for _, g := range groups {
		e.FailedTGAllocs[g] = &structs.AllocMetric{}
	}
	must.NoError(h.t, h.store.UpsertEvals(structs.MsgTypeTestSetup, h.next(), []*structs.Evaluation{e}))
	return e.ID
}

// setAlloc changes the stored allocation a-1.
func (h *viewHarness) setAlloc(mut func(*structs.Allocation)) {
	h.t.Helper()
	stored, err := h.store.AllocByID(nil, uid("a-1"))
	must.NoError(h.t, err)
	a := stored.Copy()
	mut(a)
	must.NoError(h.t, h.store.UpsertAllocs(structs.MsgTypeTestSetup, h.next(), []*structs.Allocation{a.Copy()}))
	must.NoError(h.t, h.store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.next(), []*structs.Allocation{a}))
}

func toNode(name string) func(*structs.AllocMoveRequest) {
	return func(r *structs.AllocMoveRequest) { r.NodeID = uid(name) }
}

func toDatacenter(dc string) func(*structs.AllocMoveRequest) {
	return func(r *structs.AllocMoveRequest) { r.Datacenter = dc }
}

func force(r *structs.AllocMoveRequest) { r.Force = true }

// TestPlanAllocMove_Refusals checks every refusal of the plan, with and without
// Force, and that a plan writes nothing.
func TestPlanAllocMove_Refusals(t *testing.T) {
	ci.Parallel(t)

	setStatus := func(name, status string) func(*viewHarness, *structs.Job) {
		return func(h *viewHarness, _ *structs.Job) {
			must.NoError(h.t, h.store.UpdateNodeStatus(structs.MsgTypeTestSetup, h.next(), uid(name), status, 1, nil))
		}
	}
	jobType := func(typ string) func(*structs.Job) {
		return func(j *structs.Job) { j.Type = typ }
	}

	cases := []struct {
		name   string
		job    func(*structs.Job)
		setup  func(*viewHarness, *structs.Job)
		req    func(*structs.AllocMoveRequest)
		kind   SkipKind
		reason string

		// forced is set when Force accepts the refusal.
		forced bool
	}{
		{
			name: "stopped",
			setup: func(h *viewHarness, _ *structs.Job) {
				h.setAlloc(func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop })
			},
			kind:   KindNotRunning,
			reason: "the allocation does not run: its client status is running and its desired status is stop",
		},
		{
			name: "failed",
			setup: func(h *viewHarness, _ *structs.Job) {
				h.setAlloc(func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusFailed })
			},
			kind:   KindNotRunning,
			reason: "the allocation does not run: its client status is failed and its desired status is run",
		},
		{
			name: "marked",
			setup: func(h *viewHarness, _ *structs.Job) {
				h.setAlloc(func(a *structs.Allocation) { a.DesiredTransition.Migrate = pointer.Of(true) })
			},
			kind: KindAlreadyMoving,
			reason: `the allocation is being moved already; if it does not stop, "norca alloc stop ` + uid("a-1") +
				`" starts its evaluation again`,
		},
		{
			name: "client status unknown",
			setup: func(h *viewHarness, _ *structs.Job) {
				h.setAlloc(func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusUnknown })
			},
			kind:   KindClientUnknown,
			reason: "the client status of the allocation is unknown: a second copy of it could run",
		},
		{
			name:   "node down",
			setup:  setStatus("n-1", structs.NodeStatusDown),
			kind:   KindClientUnknown,
			reason: "node " + uid("n-1") + " of the allocation is down: a second copy of it could run",
		},
		{
			name:   "node disconnected",
			setup:  setStatus("n-1", structs.NodeStatusDisconnected),
			kind:   KindClientUnknown,
			reason: "node " + uid("n-1") + " of the allocation is disconnected",
		},
		{
			name: "node gone",
			setup: func(h *viewHarness, _ *structs.Job) {
				must.NoError(t, h.store.DeleteNode(structs.MsgTypeTestSetup, h.next(), []string{uid("n-1")}))
			},
			kind:   KindClientUnknown,
			reason: "node " + uid("n-1") + " of the allocation is gone",
		},
		{
			name:   "system job",
			job:    jobType(structs.JobTypeSystem),
			kind:   KindJobType,
			reason: "a system job",
		},
		{
			name:   "sysbatch job",
			job:    jobType(structs.JobTypeSysBatch),
			kind:   KindJobType,
			reason: "a sysbatch job",
		},
		{
			name: "job stopped",
			setup: func(h *viewHarness, job *structs.Job) {
				h.updateJob(job, func(j *structs.Job) { j.Stop = true })
			},
			kind:   KindNoPlacement,
			reason: "job default/web places no replacement of the allocation",
		},
		{
			name: "job gone",
			setup: func(h *viewHarness, job *structs.Job) {
				must.NoError(t, h.store.DeleteJob(h.next(), job.Namespace, job.ID))
			},
			kind:   KindNoPlacement,
			reason: "job default/web places no replacement of the allocation",
		},
		{
			name: "group gone",
			setup: func(h *viewHarness, job *structs.Job) {
				h.updateJob(job, func(j *structs.Job) { j.TaskGroups[0].Name = "other" })
			},
			kind:   KindNoPlacement,
			reason: "group web",
		},
		{
			name: "count 0",
			setup: func(h *viewHarness, job *structs.Job) {
				h.updateJob(job, func(j *structs.Job) { j.TaskGroups[0].Count = 0 })
			},
			kind:   KindNoPlacement,
			reason: "group web",
		},
		{
			name:   "deployment initializing",
			setup:  func(h *viewHarness, job *structs.Job) { h.deployment(job, structs.DeploymentStatusInitializing) },
			kind:   KindDeployment,
			reason: "of job default/web is initializing",
		},
		{
			name:   "deployment pending",
			setup:  func(h *viewHarness, job *structs.Job) { h.deployment(job, structs.DeploymentStatusPending) },
			kind:   KindDeployment,
			reason: "of job default/web is pending",
		},
		{
			name:   "deployment running",
			setup:  func(h *viewHarness, job *structs.Job) { h.deployment(job, structs.DeploymentStatusRunning) },
			kind:   KindDeployment,
			reason: "of job default/web is running",
		},
		{
			name:   "deployment paused",
			setup:  func(h *viewHarness, job *structs.Job) { h.deployment(job, structs.DeploymentStatusPaused) },
			kind:   KindDeployment,
			reason: "of job default/web is paused",
		},
		{
			name: "canaries of a failed deployment",
			setup: func(h *viewHarness, job *structs.Job) {
				h.deployment(job, structs.DeploymentStatusFailed, func(d *structs.Deployment) {
					d.TaskGroups["web"].DesiredCanaries = 1
				})
			},
			kind:   KindDeployment,
			reason: "job default/web does not place its version 0 yet",
		},
		{
			name: "blocked group",
			setup: func(h *viewHarness, job *structs.Job) {
				job = h.updateJob(job, func(j *structs.Job) { j.TaskGroups[0].Count = 2 })
				h.blocked(job, "web")
			},
			kind:   KindBlockedGroup,
			reason: "is blocked for group web of job default/web: the scheduler would stop the allocation and not try its replacement",
		},
		{
			name:   "its own node",
			req:    toNode("n-1"),
			kind:   KindSameNode,
			reason: "the allocation runs on node n-1 already",
		},
		{
			name: "node ineligible",
			setup: func(h *viewHarness, _ *structs.Job) {
				h.addNode("n-4", "default", "dc1", func(n *structs.Node) {
					n.SchedulingEligibility = structs.NodeSchedulingIneligible
				})
			},
			req:    toNode("n-4"),
			kind:   KindNoFit,
			reason: "the allocation does not fit node n-4: node is not eligible",
		},
		{
			name:   "node of another pool",
			setup:  func(h *viewHarness, _ *structs.Job) { h.addNode("n-4", "gpu", "dc1") },
			req:    toNode("n-4"),
			kind:   KindNoFit,
			reason: "the allocation does not fit node n-4: node is not in the node pool of the job",
		},
		{
			name:   "fits nowhere",
			job:    nowhere,
			kind:   KindNoFit,
			reason: "the allocation fits no other node of datacenter dc1: 2 nodes checked, ",
		},
		{
			name: "alone in its datacenter",
			setup: func(h *viewHarness, _ *structs.Job) {
				must.NoError(t, h.store.DeleteNode(structs.MsgTypeTestSetup, h.next(), []string{uid("n-2"), uid("n-3")}))
			},
			kind:   KindNoFit,
			reason: "the allocation fits no other node of datacenter dc1: 0 nodes checked",
		},
		{
			name:   "datacenter without nodes",
			req:    toDatacenter("dc9"),
			kind:   KindNoFit,
			reason: "the allocation fits no node of datacenter dc9: 0 nodes checked",
		},
		{
			name:   "datacenter the job does not allow",
			job:    func(j *structs.Job) { j.Datacenters = []string{"dc1"} },
			req:    toDatacenter("dc2"),
			kind:   KindNoFit,
			reason: "the allocation fits no node of datacenter dc2: 2 nodes checked, node is not in a datacenter of the job (2)",
		},
		{
			name: "another version",
			setup: func(h *viewHarness, job *structs.Job) {
				h.updateJob(job, func(j *structs.Job) { j.Meta["owner"] = "new" })
			},
			kind:   KindVersionChange,
			reason: "the allocation runs version 0 of job default/web, and its replacement would run version 1",
			forced: true,
		},
		{
			name: "registered again",
			setup: func(h *viewHarness, job *structs.Job) {
				must.NoError(t, h.store.DeleteJob(h.next(), job.Namespace, job.ID))
				h.addJob("web")
			},
			kind: KindVersionChange,
			reason: "the allocation runs version 0 of an earlier registration of job default/web, " +
				"and its replacement would run version 0",
			forced: true,
		},
		{
			name: "host volume",
			job:  hostVolume,
			setup: func(h *viewHarness, _ *structs.Job) {
				h.addNode("n-2", "default", "dc1", withHostVolume)
			},
			kind:   KindDataLoss,
			reason: "the data of the allocation stays on node n-1: the group has host volumes",
			forced: true,
		},
		{
			name:   "sticky disk without migrate",
			job:    func(j *structs.Job) { j.TaskGroups[0].EphemeralDisk.Sticky = true },
			kind:   KindDataLoss,
			reason: "the data of the allocation stays on node n-1: the group has a sticky ephemeral disk that does not migrate",
			forced: true,
		},
		{
			name:   "batch job",
			job:    jobType(structs.JobTypeBatch),
			kind:   KindBatchRestart,
			reason: "job default/web is a batch job: the replacement starts over",
			forced: true,
		},
		{
			name: "batch job, interrupted work is not done again",
			job: func(j *structs.Job) {
				j.Type = structs.JobTypeBatch
				j.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: structs.RescheduleInterruptedFail}
			},
			kind: KindBatchRestart,
			reason: "job default/web is a batch job that does not do interrupted work again: " +
				"the move ends the work, and nothing takes its place",
			forced: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mut []func(*structs.Job)
			if tc.job != nil {
				mut = append(mut, tc.job)
			}
			h, job := moveHarness(t, mut...)
			if tc.setup != nil {
				tc.setup(h, job)
			}
			var req []func(*structs.AllocMoveRequest)
			if tc.req != nil {
				req = append(req, tc.req)
			}
			before, err := h.store.LatestIndex()
			must.NoError(t, err)

			res := h.mustRefuseMove(tc.kind, tc.reason, req...)
			must.False(t, res.Forced)
			must.False(t, res.Moved)
			must.Eq(t, uid("a-1"), res.AllocID)
			must.Eq(t, uid("n-1"), res.NodeID)
			if !tc.forced {
				must.SliceEmpty(t, res.Warnings, must.Sprint("Force does not help"))
				res = h.mustRefuseMove(tc.kind, tc.reason, append(req, force)...)
				must.False(t, res.Forced)
				must.SliceEmpty(t, res.Warnings)
			} else {
				must.Eq(t, []string{res.Refusal}, res.Warnings)
				forced, _ := h.mustMove(append(req, force)...)
				must.True(t, forced.Forced)
				must.Eq(t, res.Warnings, forced.Warnings)
			}

			after, err := h.store.LatestIndex()
			must.NoError(t, err)
			must.Eq(t, before, after, must.Sprint("a plan writes nothing"))
		})
	}
}

// withHostVolume gives a node the volume of hostVolume.
func withHostVolume(n *structs.Node) {
	n.HostVolumes = map[string]*structs.ClientHostVolumeConfig{"data": {Name: "data", Path: "/data"}}
}

// TestPlanAllocMove_Errors checks that an allocation and a node that do not
// exist are errors, whatever their ID looks like, and come before a refusal.
func TestPlanAllocMove_Errors(t *testing.T) {
	ci.Parallel(t)

	h, _ := moveHarness(t)
	h.setAlloc(func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop })

	for _, id := range []string{uuid.Generate(), uid("n-2")[:8], "n-2"} {
		res, target, err := h.planMove(func(r *structs.AllocMoveRequest) { r.NodeID = id })
		must.ErrorIs(t, err, ErrNodeNotFound)
		must.EqError(t, err, "node "+id+" not found")
		must.Nil(t, res)
		must.Nil(t, target)

		_, _, err = h.planMove(func(r *structs.AllocMoveRequest) { r.AllocID = id })
		must.True(t, structs.IsErrUnknownAllocation(err), must.Sprint(err))
	}
}

// TestPlanAllocMove_VersionChange checks an allocation that kept the old
// version of its job after a rollout: a cancelled deployment lets the scheduler
// replace it with the new version, which needs Force. An active one refuses, and a
// failed one: the scheduler would not place the new version.
func TestPlanAllocMove_VersionChange(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		status string
		kind   SkipKind
	}{
		{structs.DeploymentStatusCancelled, KindVersionChange},
		{structs.DeploymentStatusFailed, KindDeployment},
		{structs.DeploymentStatusPaused, KindDeployment},
	} {
		t.Run(tc.status, func(t *testing.T) {
			h, job := moveHarness(t)
			current := h.updateJob(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"V": "1"} })
			h.deployment(current, tc.status)

			res := h.mustRefuseMove(tc.kind, "")
			if tc.kind != KindVersionChange {
				h.mustRefuseMove(tc.kind, "", force)
				return
			}
			must.StrContains(t, res.Refusal, "runs version 0")
			must.StrContains(t, res.Refusal, "would run version 1")

			forced, target := h.mustMove(force)
			must.True(t, forced.Forced)
			must.Eq(t, []string{res.Refusal}, forced.Warnings)
			must.Eq(t, 1, target.JobVersion)
		})
	}
}

// TestPlanAllocMove_BlockedGroup checks that only a blocked evaluation that
// names the group of the allocation refuses its move, and that the text names
// it.
func TestPlanAllocMove_BlockedGroup(t *testing.T) {
	ci.Parallel(t)

	h, job := moveHarness(t)
	h.blocked(job, "huge")
	other := h.addJob("other")
	h.blocked(other, "web")
	h.mustMove()

	// The group has its only allocation: it was placed since.
	id := h.blocked(job, "huge", "web")
	h.mustMove()

	h.updateJob(job, func(j *structs.Job) { j.TaskGroups[0].Count = 2 })
	h.mustRefuseMove(KindBlockedGroup, "evaluation "+id+" is blocked for group web of job default/web")
}

func TestBlockedGroups(t *testing.T) {
	ci.Parallel(t)

	h, job := moveHarness(t)
	groups, err := blockedGroups(h.store, job.Namespace, job.ID)
	must.NoError(t, err)
	must.MapEmpty(t, groups)

	// An evaluation that is not blocked says nothing, and the newest blocked one
	// names the group.
	h.blocked(job, "web", "db")
	last := h.blocked(job, "web")
	done := mock.Eval()
	done.Namespace, done.JobID, done.Status = job.Namespace, job.ID, structs.EvalStatusComplete
	done.FailedTGAllocs = map[string]*structs.AllocMetric{"cache": {}}
	must.NoError(t, h.store.UpsertEvals(structs.MsgTypeTestSetup, h.next(), []*structs.Evaluation{done}))

	groups, err = blockedGroups(h.store, job.Namespace, job.ID)
	must.NoError(t, err)
	must.MapLen(t, 2, groups)
	must.Eq(t, last, groups["web"])
	must.MapContainsKey(t, groups, "db")
}

// TestPlanAllocMove_ForceShowsAll checks that one refusal shows all that Force
// would accept.
func TestPlanAllocMove_ForceShowsAll(t *testing.T) {
	ci.Parallel(t)

	h, _ := moveHarness(t, hostVolume, func(j *structs.Job) { j.Type = structs.JobTypeBatch })
	h.addNode("n-3", "default", "dc1", withHostVolume)

	res := h.mustRefuseMove(KindDataLoss, "host volumes")
	must.Len(t, 2, res.Warnings)
	must.Eq(t, res.Refusal, res.Warnings[0])
	must.StrContains(t, res.Warnings[1], "a batch job")
	must.Eq(t, uid("n-3"), res.TargetNodeID)

	forced, _ := h.mustMove(force)
	must.Eq(t, res.Warnings, forced.Warnings)
}

// TestPlanAllocMove_ForceShowsUnchecked checks that a refusal Force accepts also
// says what the checks cannot know: after the move it is too late.
func TestPlanAllocMove_ForceShowsUnchecked(t *testing.T) {
	ci.Parallel(t)

	h, _ := moveHarness(t, csiJob, func(j *structs.Job) { j.Type = structs.JobTypeBatch })
	addCSIVolume(h, func(v *structs.CSIVolume) {
		v.RequestedTopologies = &structs.CSITopologyRequest{Required: []*structs.CSITopology{csiTopology("n-1")}}
	})

	res := h.mustRefuseMove(KindBatchRestart, "a batch job")
	must.Eq(t, []string{res.Refusal}, res.Warnings)
	must.Len(t, 1, res.Unchecked)
	must.StrContains(t, res.Unchecked[0], "CSI volume vol has requested topologies only")

	forced, _ := h.mustMove(force)
	must.True(t, forced.Forced)
	must.Eq(t, res.Warnings, forced.Warnings)
}

// TestPlanAllocMove_Targets checks which node is chosen and what the hint of the
// replacement is.
func TestPlanAllocMove_Targets(t *testing.T) {
	ci.Parallel(t)

	node := func(name string) *structs.AllocMoveTarget { return &structs.AllocMoveTarget{NodeID: uid(name)} }
	dc := func(name string) *structs.AllocMoveTarget { return &structs.AllocMoveTarget{Datacenter: name} }

	cases := []struct {
		name   string
		job    func(*structs.Job)
		setup  func(*viewHarness)
		req    func(*structs.AllocMoveRequest)
		target string // the name of the node
		hint   *structs.AllocMoveTarget
	}{
		{name: "node", req: toNode("n-3"), target: "n-3", hint: node("n-3")},
		{name: "node of another datacenter", req: toNode("e-2"), target: "e-2", hint: node("e-2")},
		{name: "other datacenter", req: toDatacenter("dc2"), target: "e-1", hint: dc("dc2")},
		{name: "own datacenter", req: toDatacenter("dc1"), target: "n-2", hint: node("n-2")},
		{name: "no target", target: "n-2", hint: node("n-2")},
		{
			name:   "the best score",
			job:    prefersNode("n-3"),
			target: "n-3", hint: node("n-3"),
		},
		{
			name:   "the best score of another datacenter",
			job:    prefersNode("e-2"),
			req:    toDatacenter("dc2"),
			target: "e-2", hint: dc("dc2"),
		},
		{
			// The scheduler would prefer its own node.
			name: "sticky disk that migrates",
			job: func(j *structs.Job) {
				j.TaskGroups[0].EphemeralDisk.Sticky, j.TaskGroups[0].EphemeralDisk.Migrate = true, true
			},
			target: "n-2", hint: node("n-2"),
		},
		{
			// A transition with an old hint and without the mark: the move
			// overwrites it.
			name: "old hint",
			setup: func(h *viewHarness) {
				h.setAlloc(func(a *structs.Allocation) {
					a.DesiredTransition.Migrate = pointer.Of(false)
					a.DesiredTransition.MigrateDatacenter = pointer.Of("dc2")
				})
			},
			target: "n-2", hint: node("n-2"),
		},
		{
			name: "off a draining node",
			setup: func(h *viewHarness) {
				must.NoError(t, h.store.UpdateNodeDrain(structs.MsgTypeTestSetup, h.next(), uid("n-1"),
					&structs.DrainStrategy{}, false, 1, nil, nil, "ops"))
			},
			target: "n-2", hint: node("n-2"),
		},
		{
			// Neither protects a node from an operator who names the allocation.
			name: "protected node without the opt-in",
			job:  func(j *structs.Job) { j.TaskGroups[0].Migrate.Rebalance = false },
			setup: func(h *viewHarness) {
				h.addNode("n-1", "default", "dc1", func(n *structs.Node) {
					n.Meta[structs.NodeMetaRebalanceProtect] = "true"
				})
			},
			target: "n-2", hint: node("n-2"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mut []func(*structs.Job)
			if tc.job != nil {
				mut = append(mut, tc.job)
			}
			h, job := moveHarness(t, mut...)
			if tc.setup != nil {
				tc.setup(h)
			}
			var req []func(*structs.AllocMoveRequest)
			if tc.req != nil {
				req = append(req, tc.req)
			}
			res, target := h.mustMove(req...)

			n, err := h.store.NodeByID(nil, uid(tc.target))
			must.NoError(t, err)
			want := *tc.hint
			want.JobCreateIndex, want.JobModifyIndex, want.JobVersion = job.CreateIndex, job.JobModifyIndex, job.Version
			must.Eq(t, &want, target)
			must.Eq(t, tc.target, res.TargetNodeName)
			must.Eq(t, n.ID, res.TargetNodeID)
			must.Eq(t, n.Datacenter, res.TargetDatacenter)
			must.Eq(t, tc.hint.NodeID, res.HintNodeID)
			must.Eq(t, tc.hint.Datacenter, res.HintDatacenter)
			must.Eq(t, "n-1", res.NodeName)
			must.Eq(t, "dc1", res.Datacenter)
			must.Eq(t, "default", res.Namespace)
			must.Eq(t, "web", res.JobID)
			must.Eq(t, "web", res.Group)
			must.False(t, res.Forced)
			must.SliceEmpty(t, res.Warnings)
			must.True(t, res.Scored)
		})
	}
}

// TestPlanAllocMove_Scores checks that the scores are those of the preferences
// of the job, and that a loss is no refusal.
func TestPlanAllocMove_Scores(t *testing.T) {
	ci.Parallel(t)

	h, _ := moveHarness(t, prefersNode("n-1"))
	res, _ := h.mustMove(toNode("n-2"))
	must.True(t, res.Scored)
	must.Eq(t, 1.0, res.ScoreBefore)
	must.Eq(t, 0.0, res.ScoreAfter)

	// Force that had nothing to accept is not reported.
	res, _ = h.mustMove(toNode("n-2"), force)
	must.False(t, res.Forced)
	must.SliceEmpty(t, res.Warnings)
}

// csiJob gives the group of a job the CSI volume vol.
func csiJob(j *structs.Job) {
	j.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {
		Name: "data", Type: structs.VolumeTypeCSI, Source: "vol",
		AccessMode:     structs.CSIVolumeAccessModeSingleNodeWriter,
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
	}}
}

// csiTopology is the topology of one node.
func csiTopology(node string) *structs.CSITopology {
	return &structs.CSITopology{Segments: map[string]string{"node": node}}
}

// addCSINodes stores the nodes n-1 to n-3 with the CSI plugin foo.
func addCSINodes(h *viewHarness) {
	h.t.Helper()
	for _, name := range []string{"n-1", "n-2", "n-3"} {
		h.addNode(name, "default", "dc1", func(n *structs.Node) {
			n.CSINodePlugins = map[string]*structs.CSIInfo{"foo": {
				PluginID: "foo", Healthy: true,
				NodeInfo: &structs.CSINodeInfo{ID: n.ID, MaxVolumes: 10, AccessibleTopology: csiTopology(n.Name)},
			}}
		})
	}
}

// addCSIVolume stores the volume vol, changed by mut, whose only write claim a-1
// holds, and the nodes n-1 to n-3 with its plugin.
func addCSIVolume(h *viewHarness, mut func(*structs.CSIVolume)) {
	h.t.Helper()
	addCSINodes(h)
	vol := structs.NewCSIVolume("vol", h.next())
	vol.PluginID, vol.Namespace = "foo", structs.DefaultNamespace
	vol.RequestedCapabilities = []*structs.CSIVolumeCapability{{
		AccessMode:     structs.CSIVolumeAccessModeSingleNodeWriter,
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
	}}
	mut(vol)
	must.NoError(h.t, h.store.UpsertCSIVolume(h.next(), []*structs.CSIVolume{vol}))
	must.NoError(h.t, h.store.CSIVolumeClaim(h.next(), vol.Namespace, vol.ID, &structs.CSIVolumeClaim{
		AllocationID: uid("a-1"), NodeID: uid("n-1"), Mode: structs.CSIVolumeClaimWrite,
		AccessMode:     structs.CSIVolumeAccessModeSingleNodeWriter,
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
		State:          structs.CSIVolumeClaimStateTaken,
	}))
}

// TestPlanAllocMove_Feasibility checks that the checks of the scheduler refuse a
// node when it is named, and leave it out when it is not: n-2 is refused, and n-3
// is not.
func TestPlanAllocMove_Feasibility(t *testing.T) {
	ci.Parallel(t)

	// put changes the stored nodes n-1 to n-3.
	put := func(h *viewHarness, mut func(n *structs.Node)) {
		for i := 1; i <= 3; i++ {
			h.addNode(fmt.Sprintf("n-%d", i), "default", "dc1", mut)
		}
	}

	cases := []struct {
		name   string
		job    func(*structs.Job)
		setup  func(h *viewHarness, job *structs.Job)
		reason string

		// unchecked is a part of the only text of Unchecked for the move to n-3, ""
		// for none.
		unchecked string
	}{
		{
			name: "static port",
			job:  staticPort,
			setup: func(h *viewHarness, _ *structs.Job) {
				h.addAlloc("o-1", "n-2", h.addJob("other", staticPort), usePort)
			},
			reason: "reserved port collision",
		},
		{
			name: "device",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "gpu", Count: 1}}
			},
			setup: func(h *viewHarness, _ *structs.Job) {
				put(h, func(n *structs.Node) {
					if n.Name == "n-2" {
						return
					}
					n.NodeResources.Devices = []*structs.NodeDeviceResource{{
						Vendor: "nvidia", Type: "gpu", Name: "1080ti",
						Instances: []*structs.NodeDevice{{ID: n.Name, Healthy: true}},
					}}
				})
			},
			reason: "missing devices",
		},
		{
			name: "distinct_hosts",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Count = 2
				j.Constraints = append(j.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts})
			},
			setup:  func(h *viewHarness, job *structs.Job) { h.addAlloc("a-2", "n-2", job) },
			reason: "distinct_hosts",
		},
		{
			name: "required separate",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Separate = []*structs.AllocAffinity{{
					Selector: map[string]string{"app": "noisy"}, Scope: "${node.unique.id}", Required: true,
				}}
			},
			setup: func(h *viewHarness, _ *structs.Job) {
				h.addAlloc("o-1", "n-2", h.addJob("other", func(j *structs.Job) { j.Meta = map[string]string{"app": "noisy"} }))
			},
			reason: "separate",
		},
		{
			name: "CSI topology",
			job:  csiJob,
			setup: func(h *viewHarness, _ *structs.Job) {
				addCSIVolume(h, func(v *structs.CSIVolume) {
					v.Topologies = []*structs.CSITopology{csiTopology("n-1"), csiTopology("n-3")}
				})
			},
			reason: "did not meet topology requirement",
		},
		{
			name: "CSI topology that was requested only",
			job:  csiJob,
			setup: func(h *viewHarness, _ *structs.Job) {
				addCSIVolume(h, func(v *structs.CSIVolume) {
					v.RequestedTopologies = &structs.CSITopologyRequest{Required: []*structs.CSITopology{csiTopology("n-1")}}
				})
				h.addNode("n-2", "default", "dc1")
			},
			reason:    "CSI plugin foo is missing",
			unchecked: "CSI volume vol has requested topologies only",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, job := moveHarness(t, tc.job)
			tc.setup(h, job)

			res := h.mustRefuseMove(KindNoFit, "the allocation does not fit node n-2: ", toNode("n-2"))
			must.StrContains(t, res.Refusal, tc.reason)
			must.SliceEmpty(t, res.Unchecked, must.Sprint("Force does not help"))
			must.Eq(t, uid("n-2"), res.TargetNodeID)
			must.Eq(t, "", res.HintNodeID)

			for _, req := range []func(*structs.AllocMoveRequest){toNode("n-3"), toDatacenter("dc1")} {
				res, _ = h.mustMove(req)
				must.Eq(t, uid("n-3"), res.TargetNodeID)
				must.False(t, res.Forced)
				must.SliceEmpty(t, res.Warnings)
				if tc.unchecked == "" {
					must.SliceEmpty(t, res.Unchecked)
					continue
				}
				must.Len(t, 1, res.Unchecked)
				must.StrContains(t, res.Unchecked[0], tc.unchecked)
			}
		})
	}

	t.Run("quota", func(t *testing.T) {
		h := newViewHarness(t)
		h.addNodes("n", "default", "dc1", 2)
		spec := &structs.QuotaSpec{Name: "small", Limits: []*structs.QuotaLimit{{
			Region: "global", RegionLimit: &structs.Resources{CPU: 500},
		}}}
		spec.Canonicalize()
		spec.SetHash()
		must.NoError(t, h.store.UpsertQuotaSpecs(structs.MsgTypeTestSetup, h.next(), []*structs.QuotaSpec{spec}))
		ns := mock.Namespace()
		ns.Quota = spec.Name
		must.NoError(t, h.store.UpsertNamespaces(h.next(), []*structs.Namespace{ns}))
		job := h.addJob("web", func(j *structs.Job) {
			j.Namespace, j.TaskGroups[0].Count, j.TaskGroups[0].Update = ns.Name, 1, nil
		})
		h.addAlloc("a-1", "n-1", job)

		// The allocation gives back what its replacement uses.
		h.mustMove(toNode("n-2"))

		h.updateJob(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = 600 })
		h.mustRefuseMove(KindNoFit, "quota: cpu exhausted (600 > 500)", toNode("n-2"), force)
	})
}
