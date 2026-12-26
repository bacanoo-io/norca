// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// noUpdateBlock is a gatePrevious whose job has no update block, so no deployment and no stable
// version.
func noUpdateBlock(t *testing.T, nodes, count int) *gatePrevious {
	g := &gatePrevious{t: t}
	g.h, g.nodes, g.job = rvHarness(t, nodes, rvJob(count, func(tg *structs.TaskGroup) {
		tg.Tasks[0].Resources.CPU = 2500
	}))
	g.eval()
	return g
}

// canaries registers versions with a canary each that nobody promotes.
func (g *gatePrevious) canaries(versions int) {
	for i := range versions {
		g.register(func(j *structs.Job) {
			tg := j.TaskGroups[0]
			tg.Tasks[0].Env = map[string]string{"tasks": fmt.Sprint("canary", i)}
			tg.Update = structs.DefaultUpdateStrategy.Copy()
			tg.Update.Canary, tg.Constraints = 1, nil
		})
		g.eval()
		g.report()
	}
}

// noneUnpromoted checks that no allocation but the canary has the current version.
func (g *gatePrevious) noneUnpromoted() {
	g.t.Helper()
	allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
	must.NoError(g.t, err)
	for _, a := range allocs {
		if !a.TerminalStatus() && a.Job.Version == g.job.Version {
			must.True(g.t, a.DeploymentStatus.IsCanary(), must.Sprintf("%s runs version %d, which nobody promoted", a.Name, a.Job.Version))
		}
	}
}

// Version 2 found no node for one allocation, which goes on with version 1. Of the
// two the state keeps version 2 only. The allocation is lost: its replacement gets version 1, as
// the lost one carries it.
func TestServiceSched_Canaries_OlderOfTwoVersions(t *testing.T) {
	ci.Parallel(t)
	for _, versions := range []int{3, 8} {
		t.Run(fmt.Sprint(versions), func(t *testing.T) {
			g := noUpdateBlock(t, 3, 3)
			first := g.job.Version
			g.report()
			for _, n := range g.nodes[:2] {
				up := n.Copy()
				up.Meta["new"] = "yes"
				must.NoError(t, up.ComputeClass())
				must.NoError(t, g.h.State.UpsertNode(structs.MsgTypeTestSetup, g.h.NextIndex(), up))
			}
			g.register(func(j *structs.Job) {
				destructiveChange(j)
				j.TaskGroups[0].Constraints = []*structs.Constraint{{LTarget: "${meta.new}", RTarget: "yes", Operand: "="}}
			})
			second := g.job.Version
			g.eval()
			g.report()
			live := rvLive(t, g.h, g.job)
			must.Len(t, 1, live[first])
			must.Len(t, 2, live[second])
			g.canaries(versions)
			g.lose(live[first][0])
			for range 3 {
				must.NoError(t, g.h.State.UpsertNode(structs.MsgTypeTestSetup, g.h.NextIndex(), mock.Node()))
			}
			g.eval()
			t.Log(rvLive(t, g.h, g.job))
			g.noneUnpromoted()
		})
	}
}

// The first version of a job without an update block has a place that no allocation ever had,
// since no node had room. A version with a canary that nobody promotes comes, and then nodes with
// room, or an allocation is lost too. No other allocation has the version that waits.
func TestServiceSched_Canaries_EmptyPlace(t *testing.T) {
	ci.Parallel(t)
	for _, lose := range []bool{false, true} {
		for _, removed := range []bool{false, true} {
			t.Run(fmt.Sprintf("lost %v, collected %v", lose, removed), func(t *testing.T) {
				job := rvJob(3, func(tg *structs.TaskGroup) { tg.Tasks[0].Resources.CPU = 2500 })
				job.Version = 0
				g := &gatePrevious{t: t}
				g.h, g.nodes, g.job = rvHarness(t, 2, job)
				must.Eq(t, 0, g.job.Version)
				g.eval()
				g.runs(0, 1)
				g.canaries(1)
				if lose {
					g.lose(0)
				}
				if removed {
					allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
					must.NoError(t, err)
					for _, a := range allocs {
						if a.TerminalStatus() {
							must.NoError(t, g.h.State.DeleteEval(g.h.NextIndex(), nil, []string{a.ID}, false))
						}
					}
				}
				for range 4 {
					must.NoError(t, g.h.State.UpsertNode(structs.MsgTypeTestSetup, g.h.NextIndex(), mock.Node()))
				}
				g.eval()
				g.eval()
				t.Log(rvLive(t, g.h, g.job))
				g.noneUnpromoted()
			})
		}
	}
}

// A job without an update block runs. The canary of the next version fails its deployment, and
// the group was scaled up meanwhile: the added place gets the version that runs, not the one
// whose canary failed.
func TestServiceSched_Canaries_ScaleUpAfterFailed(t *testing.T) {
	ci.Parallel(t)
	for _, first := range []uint64{0, 1} {
		t.Run(fmt.Sprintf("version %d runs", first), func(t *testing.T) {
			job := rvJob(2)
			job.Version = first
			g := &gatePrevious{t: t}
			g.h, g.nodes, g.job = rvHarness(t, 5, job)
			if first == 1 {
				g.register(func(j *structs.Job) { destructiveChange(j) })
			}
			g.eval()
			g.runs(0, 1)
			g.canaries(1)
			g.scale(3)
			d, err := g.h.State.LatestDeploymentByJobID(nil, g.job.Namespace, g.job.ID)
			must.NoError(t, err)
			d = d.Copy()
			d.Status = structs.DeploymentStatusFailed
			must.NoError(t, g.h.State.UpsertDeployment(g.h.NextIndex(), d))
			g.eval()
			g.eval()
			allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
			must.NoError(t, err)
			for _, a := range allocs {
				t.Log(a.Name, a.Job.Version, a.DesiredStatus, a.DeploymentStatus.IsCanary())
			}
			g.noneUnpromoted()
		})
	}
}
