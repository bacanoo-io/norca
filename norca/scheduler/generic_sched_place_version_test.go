// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// versionCase is a job with several versions. The versions
// have a letter each:
//
//	o  an older one that still has an allocation
//	s  the one that serves: the newest one that was promoted, approved, or had nothing to wait for
//	x  a later one that nobody promoted or approved, or whose rollout failed
//	c  the current one
type versionCase struct {
	*gatePrevious
	update  bool // the versions that serve have an update block
	empty   bool // one place of the group never had an allocation
	names   map[uint64]string
	acts    int // the index of the allocation that something happens to
	content int
}

func newVersionCase(t *testing.T, first uint64, update, empty bool) *versionCase {
	job := rvJob(3, func(tg *structs.TaskGroup) {
		tg.Tasks[0].Resources.CPU = 2500
		tg.MaxClientDisconnect = pointer.Of(time.Hour)
		if update {
			rvUpdate(3, 0)(tg)
		}
	})
	if update {
		job.Update = *job.TaskGroups[0].Update
	}
	job.Version, job.Stable = first, false
	p := &versionCase{gatePrevious: &gatePrevious{t: t}, update: update, empty: empty, names: map[uint64]string{}, acts: 1}
	nodes := 3
	if empty {
		nodes = 2
	}
	p.h, p.nodes, p.job = rvHarness(t, nodes, job)
	return p
}

// add gives the cluster nodes, with room for one allocation each.
func (p *versionCase) add(nodes int) {
	for range nodes {
		n := mock.Node()
		n.Meta["new"] = "yes"
		must.NoError(p.t, n.ComputeClass())
		must.NoError(p.t, p.h.State.UpsertNode(structs.MsgTypeTestSetup, p.h.NextIndex(), n))
		p.nodes = append(p.nodes, n)
	}
}

// serve lets the current version run in all places.
func (p *versionCase) serve(letter string) {
	p.eval()
	p.report()
	p.names[p.job.Version] = letter
	if d := p.deployment(); d != nil && d.JobVersion == p.job.Version && d.Status != structs.DeploymentStatusFailed {
		d.Status = structs.DeploymentStatusSuccessful
		must.NoError(p.t, p.h.State.UpsertDeployment(p.h.NextIndex(), d))
	}
}

func (p *versionCase) deployment() *structs.Deployment {
	d, err := p.h.State.LatestDeploymentByJobID(nil, p.job.Namespace, p.job.ID)
	must.NoError(p.t, err)
	return d.Copy()
}

func (p *versionCase) status(status string) {
	d := p.deployment()
	must.Eq(p.t, p.job.Version, d.JobVersion)
	d.Status = status
	must.NoError(p.t, p.h.State.UpsertDeployment(p.h.NextIndex(), d))
}

// version registers a version with other tasks.
func (p *versionCase) version(letter string, canary int, change ...func(*structs.Job)) {
	p.content++
	p.register(func(j *structs.Job) {
		j.Stable = false
		tg := j.TaskGroups[0]
		tg.Tasks[0].Env = map[string]string{"content": fmt.Sprint(p.content)}
		tg.Update, tg.Constraints, j.Update = nil, nil, structs.UpdateStrategy{}
		if p.update || canary > 0 {
			rvUpdate(3, canary)(tg)
			j.Update = *tg.Update
		}
		for _, c := range change {
			c(j)
		}
	})
	p.names[p.job.Version] = letter
}

func (p *versionCase) canaryWaits(letter string) {
	p.version(letter, 1)
	p.add(1)
	p.eval()
	p.report()
	d := p.deployment()
	must.Eq(p.t, p.job.Version, d.JobVersion)
	must.Eq(p.t, 1, d.TaskGroups["web"].DesiredCanaries)
}

func (p *versionCase) allocs() []*structs.Allocation {
	allocs, err := p.h.State.AllocsByJob(nil, p.job.Namespace, p.job.ID, true)
	must.NoError(p.t, err)
	return allocs
}

// alloc returns the running allocation that something happens to.
func (p *versionCase) alloc(canary bool) *structs.Allocation {
	var found []*structs.Allocation
	for _, a := range p.allocs() {
		if !a.TerminalStatus() && a.DeploymentStatus.IsCanary() == canary && (canary || int(a.Index()) == p.acts) {
			found = append(found, a)
		}
	}
	must.Len(p.t, 1, found)
	return found[0]
}

// placeStates are what the versions of the job came to, and what the places get then: the
// letter of the version, * for a canary, and after a slash that of the version whose deployment
// the allocation is part of. The first one is for versions without an update block, the
// second one for those that have one. "-" is a place that is not filled.
var placeStates = []struct {
	name  string
	build func(*versionCase)

	// scaled is for a place that a scaling adds, empty for one that never had an allocation,
	// replaced for that of an allocation that the group lost, however that was, and canary
	// for that of a canary.
	scaled, empty, replaced, canary [2]string

	// except has the kinds of replaced for which the second one is another.
	except map[string]string
}{
	{"one version", func(p *versionCase) { p.serve("c") }, [2]string{"c", "c"}, [2]string{"c", "c"}, [2]string{"c", "c"}, [2]string{}, nil},
	{"canary waits", func(p *versionCase) { p.serve("s"); p.canaryWaits("c") }, [2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s/s"}, [2]string{"c*/c", "c*/c"}, nil},
	{"canary paused", func(p *versionCase) {
		p.serve("s")
		p.canaryWaits("c")
		p.status(structs.DeploymentStatusPaused)
	}, [2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s/s"}, [2]string{"-", "-"}, nil},
	{"canary failed", func(p *versionCase) {
		p.serve("s")
		p.canaryWaits("c")
		p.status(structs.DeploymentStatusFailed)
	}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s/s"}, [2]string{"-", "-"}, nil},
	{"two canaries, waits", func(p *versionCase) { p.serve("s"); p.canaryWaits("x"); p.canaryWaits("c") }, [2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s/s"}, [2]string{"c*/c", "c*/c"}, nil},
	{"two canaries, failed", func(p *versionCase) {
		p.serve("s")
		p.canaryWaits("x")
		p.status(structs.DeploymentStatusFailed)
		p.canaryWaits("c")
		p.status(structs.DeploymentStatusFailed)
	}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s/s"}, [2]string{"-", "-"}, nil},
	{"older one too, waits", func(p *versionCase) { p.older(); p.canaryWaits("c") }, [2]string{"-", "-"}, [2]string{}, [2]string{"s", "s/s"}, [2]string{"c*/c", "c*/c"}, nil},
	{"older one too, failed", func(p *versionCase) {
		p.older()
		p.canaryWaits("c")
		p.status(structs.DeploymentStatusFailed)
	}, [2]string{"s", "s"}, [2]string{}, [2]string{"s", "s/s"}, [2]string{"-", "-"}, nil},
	{"block taken out, waits", func(p *versionCase) { p.blockOut(); p.canaryWaits("c") }, [2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s"}, [2]string{"c*/c", "c*/c"}, nil},
	{"block taken out, failed", func(p *versionCase) {
		p.blockOut()
		p.canaryWaits("c")
		p.status(structs.DeploymentStatusFailed)
	}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"-", "-"}, nil},
	{"rollout after a promotion, waits", func(p *versionCase) { p.promoted(); p.canaryWaits("c") }, [2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s/s", "s/s"}, [2]string{"c*/c", "c*/c"}, nil},
	// The promoted canary is the third allocation, so no place is empty
	{"rollout after a promotion, failed", func(p *versionCase) {
		p.promoted()
		p.canaryWaits("c")
		p.status(structs.DeploymentStatusFailed)
	}, [2]string{"s", "s"}, [2]string{"-", "-"}, [2]string{"s/s", "s/s"}, [2]string{"-", "-"}, nil},
	{"deployment collected, waits", func(p *versionCase) { p.serve("s"); p.collect(); p.canaryWaits("c") }, [2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s"}, [2]string{"c*/c", "c*/c"}, nil},
	{"deployment collected, failed", func(p *versionCase) {
		p.serve("s")
		p.collect()
		p.canaryWaits("c")
		p.status(structs.DeploymentStatusFailed)
	}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"-", "-"}, nil},
	{"rejected, canary waits", func(p *versionCase) { p.serve("s"); p.rejected(); p.canaryWaits("c") }, [2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s/s"}, [2]string{"c*/c", "c*/c"}, nil},
	{"rejected, canary failed", func(p *versionCase) {
		p.serve("s")
		p.rejected()
		p.canaryWaits("c")
		p.status(structs.DeploymentStatusFailed)
	}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s/s"}, [2]string{"-", "-"}, nil},
	{"stopped, started, waits", func(p *versionCase) {
		p.serve("s")
		p.register(func(j *structs.Job) { j.Stop = true })
		p.names[p.job.Version] = "stop"
		p.version("c", 1, func(j *structs.Job) { j.Stop = false })
		p.add(1)
		p.eval()
		p.report()
	}, [2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s/s"}, [2]string{"c*/c", "c*/c"}, nil},
	{"stopped, started, failed", func(p *versionCase) {
		p.serve("s")
		p.register(func(j *structs.Job) { j.Stop = true })
		p.names[p.job.Version] = "stop"
		p.version("c", 1, func(j *structs.Job) { j.Stop = false })
		p.add(1)
		p.eval()
		p.report()
		p.status(structs.DeploymentStatusFailed)
	}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s/s"}, [2]string{"-", "-"}, nil},
	{"revert after a failed canary", func(p *versionCase) {
		p.serve("s")
		served, err := p.h.State.JobByIDAndVersion(nil, p.job.Namespace, p.job.ID, p.job.Version)
		must.NoError(p.t, err)
		p.canaryWaits("x")
		p.status(structs.DeploymentStatusFailed)
		p.register(func(j *structs.Job) { version := j.Version; *j = *served.Copy(); j.Version = version })
		p.names[p.job.Version] = "c"
		p.eval()
	}, [2]string{"c", "c"}, [2]string{"-", "-"}, [2]string{"c", "c/c"}, [2]string{}, map[string]string{"failed": "-", "disconnected": "-"}},
	{"gate waits", func(p *versionCase) { p.serve("s"); p.gate() }, [2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s"}, [2]string{}, nil},
	{"gate waits, canary before", func(p *versionCase) { p.serve("s"); p.canaryWaits("x"); p.gate() }, [2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s"}, [2]string{}, nil},
	{"gate waits, older one too", func(p *versionCase) { p.older(); p.gate() }, [2]string{"-", "-"}, [2]string{}, [2]string{"o", "o"}, [2]string{}, nil},
	// The rollout of a version without canaries, or with promoted ones, failed. The allocation
	// with the index 1 is still of the version before, the others are of the one that failed.
	{"rollout failed", func(p *versionCase) { p.serve("s"); p.rolloutFails("c") },
		[2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s/s"}, [2]string{}, nil},
	{"its own allocation, rollout failed", func(p *versionCase) { p.serve("s"); p.rolloutFails("c"); p.acts = 0 },
		[2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s/s"}, [2]string{}, nil},
	{"promoted, rollout failed", func(p *versionCase) { p.serve("s"); p.promotedFails("c") },
		[2]string{"s", "s"}, [2]string{"-", "-"}, [2]string{"s", "s/s"}, [2]string{}, nil},
	{"the promoted canary, rollout failed", func(p *versionCase) { p.serve("s"); p.promotedFails("c"); p.acts = 0 },
		[2]string{"s", "s"}, [2]string{"-", "-"}, [2]string{"s", "s/s"}, [2]string{}, nil},
	{"two rollouts failed", func(p *versionCase) { p.serve("s"); p.rolloutFails("x"); p.rolloutFails("c"); p.acts = 0 },
		[2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s/s"}, [2]string{}, nil},
	{"block taken out, rollout failed", func(p *versionCase) { p.blockOut(); p.rolloutFails("c"); p.acts = 0 },
		[2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{}, nil},
	{"deployment collected, rollout failed", func(p *versionCase) { p.serve("s"); p.collect(); p.rolloutFails("c"); p.acts = 0 },
		[2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{}, nil},
	{"approved, rollout failed", func(p *versionCase) {
		p.serve("s")
		p.gate()
		p.approve()
		p.eval()
		p.report()
		p.status(structs.DeploymentStatusFailed)
	}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s/s"}, [2]string{}, nil},
	{"stopped, started, rollout failed", func(p *versionCase) {
		p.serve("s")
		p.register(func(j *structs.Job) { j.Stop = true })
		p.names[p.job.Version] = "stop"
		p.rolloutFails("c", func(j *structs.Job) { j.Stop = false })
		p.acts = 0
	}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s/s"}, [2]string{}, nil},
	{"rollout failed before, canary waits", func(p *versionCase) { p.serve("s"); p.rolloutFails("x"); p.canaryWaits("c"); p.acts = 0 },
		[2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s/s"}, [2]string{"c*/c", "c*/c"}, nil},
	{"rollout failed before, canary failed", func(p *versionCase) {
		p.serve("s")
		p.rolloutFails("x")
		p.canaryWaits("c")
		p.status(structs.DeploymentStatusFailed)
		p.acts = 0
	}, [2]string{"s", "s"}, [2]string{"s", "s"}, [2]string{"s", "s/s"}, [2]string{"-", "-"}, nil},
	{"rollout failed before, gate waits", func(p *versionCase) { p.serve("s"); p.rolloutFails("x"); p.gate(); p.acts = 0 },
		[2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"s", "s"}, [2]string{}, nil},

	// No version served before: nothing changes
	{"first rollout failed", func(p *versionCase) { p.firstFails("c") },
		[2]string{"c", "c"}, [2]string{"-", "-"}, [2]string{"c", "c"}, [2]string{}, map[string]string{"failed": "-", "disconnected": "-"}},
	{"first rollout failed, canary waits", func(p *versionCase) { p.firstFails("x"); p.canaryWaits("c") },
		[2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"x/x", "x/x"}, [2]string{"c*/c", "c*/c"}, nil},
	{"first rollout failed, canary failed", func(p *versionCase) {
		p.firstFails("x")
		p.canaryWaits("c")
		p.status(structs.DeploymentStatusFailed)
	}, [2]string{"x", "x"}, [2]string{"x", "x"}, [2]string{"x/x", "x/x"}, [2]string{"-", "-"}, nil},
	{"first rollout failed, gate waits", func(p *versionCase) { p.firstFails("x"); p.gate() },
		[2]string{"-", "-"}, [2]string{"-", "-"}, [2]string{"x", "x"}, [2]string{}, nil},
}

// withBlock registers versions that have an update block, whatever the case has.
func (p *versionCase) withBlock(register func()) {
	update := p.update
	p.update = true
	register()
	p.update = update
}

// firstFails lets the rollout of the first version fail. All its allocations are healthy.
func (p *versionCase) firstFails(letter string) {
	if !p.update {
		p.t.Skip("the first version has no deployment")
	}
	p.eval()
	p.report()
	p.names[p.job.Version] = letter
	p.status(structs.DeploymentStatusFailed)
}

// rolloutFails registers a version without canaries. The allocation with the index 1 stays as
// it is, since its node does not suit, then the deployment fails.
func (p *versionCase) rolloutFails(letter string, change ...func(*structs.Job)) {
	p.withBlock(func() { p.partly(letter, change...) })
	p.status(structs.DeploymentStatusFailed)
}

// promotedFails registers a version with a canary, which is promoted before the deployment fails.
func (p *versionCase) promotedFails(letter string) {
	p.canaryWaits(letter)
	p.promote()
	p.status(structs.DeploymentStatusFailed)
	p.eval()
}

func (p *versionCase) approve() {
	must.NoError(p.t, p.h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, p.h.NextIndex(), &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{DeploymentID: p.deployment().ID, Status: structs.DeploymentStatusRunning,
			Gate: &structs.DeploymentGate{Decision: structs.DeploymentGateApproved}},
	}))
	job, err := p.h.State.JobByID(nil, p.job.Namespace, p.job.ID)
	must.NoError(p.t, err)
	p.job = job
}

func (p *versionCase) gate() {
	p.version("c", 0, func(j *structs.Job) { j.Gated = true; rvUpdate(3, 0)(j.TaskGroups[0]) })
	p.eval()
	must.True(p.t, p.deployment().WaitsForApproval())
}

// older leaves the allocation with the index 1 in version o, and version s has the others.
func (p *versionCase) older() {
	p.serve("o")
	p.partly("s")
}

// partly registers a version that suits only the nodes of the other allocations, not that of the
// index 1.
func (p *versionCase) partly(letter string, change ...func(*structs.Job)) {
	for _, a := range p.allocs() {
		if a.Index() == 1 || a.TerminalStatus() {
			continue
		}
		n, err := p.h.State.NodeByID(nil, a.NodeID)
		must.NoError(p.t, err)
		n = n.Copy()
		n.Meta["new"] = "yes"
		must.NoError(p.t, n.ComputeClass())
		must.NoError(p.t, p.h.State.UpsertNode(structs.MsgTypeTestSetup, p.h.NextIndex(), n))
	}
	p.version(letter, 0, append(change, func(j *structs.Job) {
		j.TaskGroups[0].Constraints = []*structs.Constraint{{LTarget: "${meta.new}", RTarget: "yes", Operand: "="}}
	})...)
	p.eval()
	p.report()
}

// promoted leaves the allocations in version o, but for a canary of version s that was promoted.
func (p *versionCase) promoted() {
	p.serve("o")
	p.canaryWaits("s")
	p.promote()
}

// promote does it with the canary of the current version.
func (p *versionCase) promote() {
	d := p.deployment()
	d.TaskGroups["web"].Promoted = true
	must.NoError(p.t, p.h.State.UpsertDeployment(p.h.NextIndex(), d))
	up := p.alloc(true).Copy()
	up.DeploymentStatus.Canary = false
	must.NoError(p.t, p.h.State.UpsertAllocs(structs.MsgTypeTestSetup, p.h.NextIndex(), []*structs.Allocation{up}))
}

// collect deletes the deployments, as the garbage collection does.
func (p *versionCase) collect() {
	if d := p.deployment(); d != nil {
		must.NoError(p.t, p.h.State.DeleteDeployment(p.h.NextIndex(), []string{d.ID}))
	}
}

func (p *versionCase) blockOut() {
	p.serve("o")
	update := p.update
	p.update = false
	p.version("s", 0)
	p.serve("s")
	p.update = update
}

func (p *versionCase) rejected() {
	served := p.job
	p.gate()
	p.names[p.job.Version] = "x"
	d := p.deployment()
	d.Status, d.Gate.Decision = structs.DeploymentStatusFailed, structs.DeploymentGateRejected
	must.NoError(p.t, p.h.State.UpsertDeployment(p.h.NextIndex(), d))
	p.register(func(j *structs.Job) { version := j.Version; *j = *served.Copy(); j.Version = version })
	p.names[p.job.Version] = "s"
	p.eval()
	p.report()
}

// placeKinds are the ways to get a place that is to be filled.
var placeKinds = []struct {
	name string
	do   func(*versionCase)
}{
	{"scaled up", func(p *versionCase) { p.add(1); p.scale(4) }},
	{"never placed", func(p *versionCase) { p.add(1); p.eval() }},
	{"lost", func(p *versionCase) { p.add(1); p.node(p.alloc(false).NodeID, structs.NodeStatusDown); p.eval() }},
	{"lost, waited", func(p *versionCase) {
		p.node(p.alloc(false).NodeID, structs.NodeStatusDown)
		p.eval()
		p.add(1)
		p.eval()
	}},
	{"failed", func(p *versionCase) {
		p.add(1)
		up := p.alloc(false).Copy()
		rvFailedAt(time.Now().Add(-time.Hour))(up)
		must.NoError(p.t, p.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, p.h.NextIndex(), []*structs.Allocation{up}))
		p.eval()
	}},
	{"drained", func(p *versionCase) {
		p.add(1)
		a := p.alloc(false)
		must.NoError(p.t, p.h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, p.h.NextIndex(), a.NodeID, structs.NodeSchedulingIneligible, 0, nil, false))
		must.NoError(p.t, p.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, p.h.NextIndex(),
			map[string]*structs.DesiredTransition{a.ID: {Migrate: pointer.Of(true)}}, nil))
		p.eval()
	}},
	{"preempted", func(p *versionCase) {
		p.add(1)
		up := p.alloc(false).Copy()
		up.DesiredStatus, up.PreemptedByAllocation = structs.AllocDesiredStatusEvict, "other"
		must.NoError(p.t, p.h.State.UpsertAllocs(structs.MsgTypeTestSetup, p.h.NextIndex(), []*structs.Allocation{up}))
		p.eval()
	}},
	{"disconnected", func(p *versionCase) {
		p.add(1)
		a := p.alloc(false)
		p.node(a.NodeID, structs.NodeStatusDisconnected)
		p.eval()
		a, err := p.h.State.AllocByID(nil, a.ID)
		must.NoError(p.t, err)
		if a.FollowupEvalID == "" {
			return
		}
		due := &structs.Evaluation{
			ID: a.FollowupEvalID, Namespace: p.job.Namespace, JobID: p.job.ID, Priority: p.job.Priority,
			TriggeredBy: structs.EvalTriggerRetryFailedAlloc, Status: structs.EvalStatusPending, Type: p.job.Type,
		}
		must.NoError(p.t, p.h.State.UpsertEvals(structs.MsgTypeTestSetup, p.h.NextIndex(), []*structs.Evaluation{due}))
		must.NoError(p.t, p.h.Process(NewServiceScheduler, due))
	}},
	{"the canary lost", func(p *versionCase) {
		p.add(1)
		p.node(p.alloc(true).NodeID, structs.NodeStatusDown)
		p.eval()
	}},
}

// Every kind of place in every state of the versions gets the version that the rule of
// place_version.go says. A simulated drain says the same as a real one.
func TestServiceSched_PlaceVersion(t *testing.T) {
	ci.Parallel(t)
	for _, state := range placeStates {
		for _, kind := range placeKinds {
			for i, update := range []bool{false, true} {
				want := state.replaced[i]
				switch kind.name {
				case "scaled up":
					want = state.scaled[i]
				case "never placed":
					want = state.empty[i]
				case "the canary lost":
					want = state.canary[i]
				default:
					if other := state.except[kind.name]; update && other != "" {
						want = other
					}
				}
				if want == "" {
					continue // there is no such place
				}
				for _, first := range []uint64{0, 1} {
					t.Run(fmt.Sprintf("%s/%s/update block %v/from version %d", state.name, kind.name, update, first), func(t *testing.T) {
						p := newVersionCase(t, first, update, kind.name == "never placed")
						state.build(p)
						before := map[string]bool{}
						for _, a := range p.allocs() {
							before[a.ID] = true
						}
						if kind.name == "drained" && strings.HasSuffix(state.name, "failed") {
							must.Eq(t, want[:1], p.names[p.simulated()])
						}
						kind.do(p)
						must.Eq(t, want, p.placed(before))
					})
				}
			}
		}
	}
}

// simulated returns the version that a simulated drain moves the allocation with.
func (p *versionCase) simulated() uint64 {
	snap, err := p.h.State.Snapshot()
	must.NoError(p.t, err)
	c, err := NewPlacementSim(testlog.HCLogger(p.t), snap).Drained(p.alloc(false))
	must.NoError(p.t, err)
	return c.job.Version
}

// placed tells what was placed since, as placeStates does.
func (p *versionCase) placed(before map[string]bool) string {
	var out []string
	for _, a := range p.allocs() {
		if before[a.ID] {
			continue
		}
		letter := p.names[a.Job.Version]
		if a.DeploymentStatus.IsCanary() {
			letter += "*"
		}
		if a.DeploymentID != "" {
			d, err := p.h.State.DeploymentByID(nil, a.DeploymentID)
			must.NoError(p.t, err)
			letter += "/" + p.names[d.JobVersion]
		}
		out = append(out, letter)
	}
	if len(out) == 0 {
		return "-"
	}
	return strings.Join(out, " ")
}

// Version 1 has no update block, and so no deployment. It comes while that of version 0 still
// runs: what is placed is not part of that one, which ends with the same plan.
func TestServiceSched_NotInTheDeploymentBefore(t *testing.T) {
	ci.Parallel(t)
	p := newVersionCase(t, 0, true, false)
	p.eval()
	p.report()
	before := p.deployment()
	must.True(t, before.Active())
	p.update = false
	p.version("c", 0)
	p.eval()
	must.Eq(t, structs.DeploymentStatusCancelled, p.deployment().Status)
	placed := 0
	for _, a := range p.allocs() {
		if a.Job.Version == p.job.Version {
			placed++
			must.Eq(t, "", a.DeploymentID)
		}
	}
	must.Eq(t, 3, placed)
}

// Version 1 has no update block either, and only changes in place. An allocation that scaling
// added is no part of the deployment of version 0, and its update does not make it one.
func TestServiceSched_InPlaceNotInTheDeploymentBefore(t *testing.T) {
	ci.Parallel(t)
	for _, status := range []string{structs.DeploymentStatusRunning, structs.DeploymentStatusSuccessful} {
		t.Run(status, func(t *testing.T) {
			p := newVersionCase(t, 0, true, false)
			p.eval()
			p.report()
			p.add(1)
			p.scale(4)
			p.report()
			p.status(status)
			before := map[string]*structs.Allocation{}
			for _, a := range p.allocs() {
				before[a.ID] = a
			}
			must.MapLen(t, 4, before)
			p.register(func(j *structs.Job) {
				j.TaskGroups[0].Update, j.Update = nil, structs.UpdateStrategy{}
				j.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 7, Interval: time.Hour, Delay: time.Minute, DelayFunction: "constant"}
			})
			p.eval()
			must.Len(t, 4, p.allocs())
			for _, a := range p.allocs() {
				must.Eq(t, p.job.Version, a.Job.Version)
				must.Eq(t, before[a.ID].DeploymentID, a.DeploymentID, must.Sprint(a.Name))
				must.Eq(t, before[a.ID].DeploymentStatus, a.DeploymentStatus, must.Sprint(a.Name))
			}
			state := p.deployment().TaskGroups["web"]
			must.Eq(t, 3, state.PlacedAllocs)
			must.Eq(t, 3, state.DesiredTotal)
		})
	}
}

// The place that no node had room for when version s was rolled out stays empty while the
// canaries of version c wait, or while no node suits version c. When its deployment has failed,
// the place gets version s, as one that a scaling adds. A place that only version c has does
// not: that one failed.
func TestServiceSched_EmptyPlaceAfterFailedDeployment(t *testing.T) {
	ci.Parallel(t)
	for _, canary := range []int{1, 0} {
		for _, count := range []int{2, 3, 5} {
			t.Run(fmt.Sprintf("%d canaries, count %d in the version that failed", canary, count), func(t *testing.T) {
				p := newVersionCase(t, 0, true, true)
				p.serve("s")
				p.version("c", canary, func(j *structs.Job) {
					j.TaskGroups[0].Count = count
					if canary == 0 {
						j.TaskGroups[0].Constraints = []*structs.Constraint{{LTarget: "${meta.none}", RTarget: "yes", Operand: "="}}
					}
				})
				p.add(1)
				p.eval()
				p.report()
				p.add(4)
				p.eval()
				running := func() (of map[string]int) {
					of = map[string]int{}
					for _, a := range p.allocs() {
						if !a.TerminalStatus() && !a.DeploymentStatus.IsCanary() {
							of[p.names[a.Job.Version]]++
						}
					}
					return of
				}
				must.Eq(t, map[string]int{"s": 2}, running(), must.Sprint("the deployment runs"))
				p.status(structs.DeploymentStatusFailed)
				p.eval()
				must.Eq(t, map[string]int{"s": min(count, 3)}, running())
				p.scale(count + 1)
				must.Eq(t, map[string]int{"s": min(count, 3) + 1}, running())
			})
		}
	}
}

// runs counts the allocations that run by the letters of their versions.
func (p *versionCase) runs() map[string]int {
	of := map[string]int{}
	for _, a := range p.allocs() {
		if !a.TerminalStatus() {
			of[p.names[a.Job.Version]]++
		}
	}
	return of
}

// lose takes the node of the allocation with the index 0 down, and checks that the one that
// replaces it has the same index.
func (p *versionCase) lose() {
	p.t.Helper()
	p.acts = 0
	lost := p.alloc(false)
	p.node(lost.NodeID, structs.NodeStatusDown)
	p.eval()
	must.Eq(p.t, lost.ID, p.alloc(false).PreviousAllocation)
}

// After the rollout of version c failed, what runs is left alone, whatever happens to the count.
// A version that is registered then goes to all places.
func TestServiceSched_AfterFailedRollout(t *testing.T) {
	ci.Parallel(t)
	p := newVersionCase(t, 0, true, false)
	p.serve("s")
	p.rolloutFails("c")
	must.Eq(t, map[string]int{"s": 1, "c": 2}, p.runs())
	before := p.allocs()
	p.eval() // as when the same job is registered again: it is no new version
	must.Eq(t, before, p.allocs())

	p.add(4)
	p.scale(5)
	must.Eq(t, map[string]int{"s": 3, "c": 2}, p.runs())
	p.lose()
	must.Eq(t, map[string]int{"s": 4, "c": 1}, p.runs())
	p.eval()
	must.Eq(t, map[string]int{"s": 4, "c": 1}, p.runs())
	p.scale(0)
	must.Eq(t, map[string]int{}, p.runs())
	p.add(3)
	p.scale(3)
	must.Eq(t, map[string]int{"s": 3}, p.runs())

	p.version("next", 0)
	p.eval()
	must.Eq(t, map[string]int{"next": 3}, p.runs())
}

// Version c only changes in place, so all allocations have it when its rollout fails. The one
// that replaces a lost allocation gets version s, and the next evaluation does not raise it.
func TestServiceSched_FailedRolloutInPlace(t *testing.T) {
	ci.Parallel(t)
	p := newVersionCase(t, 0, true, false)
	p.serve("s")
	p.register(func(j *structs.Job) {
		j.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 7, Interval: time.Hour, Delay: time.Minute, DelayFunction: "constant"}
	})
	p.names[p.job.Version] = "c"
	p.eval()
	must.Eq(t, map[string]int{"c": 3}, p.runs())
	p.status(structs.DeploymentStatusFailed)
	p.add(1)
	p.lose()
	must.Eq(t, map[string]int{"s": 1, "c": 2}, p.runs())
	p.eval()
	must.Eq(t, map[string]int{"s": 1, "c": 2}, p.runs())
}

// An allocation of the deployment that failed, which fails too and has no attempt left, is not
// replaced. When a user asks for it, it is, with version s.
func TestServiceSched_ForceRescheduleAfterFailedRollout(t *testing.T) {
	ci.Parallel(t)
	p := newVersionCase(t, 0, true, false)
	p.serve("s")
	p.rolloutFails("c", func(j *structs.Job) {
		j.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
	})
	p.add(1)
	p.acts = 0
	failed := p.alloc(false).Copy()
	rvFailedAt(time.Now().Add(-time.Hour))(failed)
	must.NoError(t, p.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, p.h.NextIndex(), []*structs.Allocation{failed}))
	p.eval()
	must.Eq(t, map[string]int{"s": 1, "c": 1}, p.runs())

	must.NoError(t, p.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, p.h.NextIndex(),
		map[string]*structs.DesiredTransition{failed.ID: {ForceReschedule: pointer.Of(true)}}, nil))
	p.eval()
	must.Eq(t, map[string]int{"s": 2, "c": 1}, p.runs())
}

func (p *versionCase) stable(is bool) {
	must.NoError(p.t, p.h.State.UpdateJobStability(p.h.NextIndex(), p.job.Namespace, p.job.ID, p.job.Version, is))
	p.stored()
}

// forget deletes the allocations that do not run and the deployments that have ended, as the
// garbage collection does.
func (p *versionCase) forget() {
	var allocs, deployments []string
	for _, a := range p.allocs() {
		if a.TerminalStatus() {
			allocs = append(allocs, a.ID)
		}
	}
	all, err := p.h.State.DeploymentsByJobID(nil, p.job.Namespace, p.job.ID, true)
	must.NoError(p.t, err)
	for _, d := range all {
		if !d.Active() {
			deployments = append(deployments, d.ID)
		}
	}
	must.NoError(p.t, p.h.State.DeleteEval(p.h.NextIndex(), nil, allocs, false))
	must.NoError(p.t, p.h.State.DeleteDeployment(p.h.NextIndex(), deployments))
}

// Neither a deployment nor an allocation of the version that served is left. Its mark tells it.
// Without the mark no version is known to have served, and the place gets the current one.
func TestServiceSched_StableVersionAfterFailedRollout(t *testing.T) {
	ci.Parallel(t)
	for letter, isStable := range map[string]bool{"s": true, "c": false} {
		p := newVersionCase(t, 0, true, false)
		p.serve("s")
		p.stable(isStable)
		p.version("c", 0)
		p.eval()
		p.report()
		must.Eq(t, map[string]int{"c": 3}, p.runs())
		p.forget()
		p.status(structs.DeploymentStatusFailed)
		p.add(1)
		p.lose()
		want := map[string]int{"c": 2}
		want[letter]++
		must.Eq(t, want, p.runs())
	}
}

// Version c served, and its deployment is collected. The count was 0 for a while, so what came
// after that is part of another deployment of version c, and this one failed. No older version
// comes back for it.
func TestServiceSched_ServedBeforeFailedRollout(t *testing.T) {
	ci.Parallel(t)
	p := newVersionCase(t, 0, true, false)
	p.serve("s")
	p.stable(true)
	p.version("c", 0)
	p.serve("c")
	p.stable(true)
	p.scale(0)
	p.report()
	p.forget()
	p.scale(3)
	p.report()
	must.Eq(t, map[string]int{"c": 3}, p.runs())
	p.status(structs.DeploymentStatusFailed)
	p.add(1)
	p.lose()
	must.Eq(t, map[string]int{"c": 3}, p.runs())
}

// A revert makes a new version, which has the mark of the one that it brings back from its
// start. That does not say that the new one served.
func TestServiceSched_FailedRevert(t *testing.T) {
	ci.Parallel(t)
	p := newVersionCase(t, 0, true, false)
	p.serve("o")
	p.stable(true)
	older := p.job
	p.version("s", 0)
	p.serve("s")
	p.stable(true)
	p.register(func(j *structs.Job) { version := j.Version; *j = *older.Copy(); j.Version = version })
	must.True(t, p.job.Stable)
	p.names[p.job.Version] = "c"
	p.eval()
	p.report()
	must.Eq(t, map[string]int{"c": 3}, p.runs())
	p.status(structs.DeploymentStatusFailed)
	p.add(1)
	p.lose()
	must.Eq(t, map[string]int{"s": 1, "c": 2}, p.runs())
}

// While nodes are short, a promoted canary and the older allocation beside it have one index,
// and another index is missing. It ends when nodes have room: the missing ones are filled, and
// the older allocation is replaced with one of them.
func TestServiceSched_PromotedCanaryIndex(t *testing.T) {
	ci.Parallel(t)
	p := newVersionCase(t, 0, true, true)
	p.scale(1)
	p.serve("s")
	p.version("c", 1, func(j *structs.Job) { // one node has room for it
		j.TaskGroups[0].Count = 4
		j.TaskGroups[0].Constraints = []*structs.Constraint{{LTarget: "${meta.new}", RTarget: "yes", Operand: "="}}
	})
	p.add(1)
	p.eval()
	p.report()
	d := p.deployment()
	d.TaskGroups["web"].Promoted = true
	must.NoError(t, p.h.State.UpsertDeployment(p.h.NextIndex(), d))
	up := p.alloc(true).Copy()
	up.DeploymentStatus.Canary = false
	must.NoError(t, p.h.State.UpsertAllocs(structs.MsgTypeTestSetup, p.h.NextIndex(), []*structs.Allocation{up}))

	rollout := func() (indexes []uint) {
		for range 4 {
			p.eval()
			p.report()
			d := p.deployment()
			var ids []string
			indexes = nil
			for _, a := range p.allocs() {
				if a.TerminalStatus() {
					continue
				}
				indexes = append(indexes, a.Index())
				if a.DeploymentID == d.ID && !a.DeploymentStatus.HasHealth() {
					ids = append(ids, a.ID)
				}
			}
			if d.Active() && len(ids) > 0 {
				replHealthy(t, p.h, d.ID, ids...)
			}
		}
		slices.Sort(indexes)
		return indexes
	}
	must.Eq(t, []uint{0, 0}, rollout())
	p.add(4)
	must.Eq(t, []uint{0, 1, 2, 3}, rollout())
	must.Eq(t, structs.DeploymentStatusSuccessful, p.deployment().Status)
	for _, a := range p.allocs() {
		must.True(t, a.TerminalStatus() || a.Job.Version == p.job.Version)
	}
}
