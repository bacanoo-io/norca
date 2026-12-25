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
