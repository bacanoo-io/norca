// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package check_test

import (
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// g[0] runs with version 1. After the rollout of version 3 failed, that does not come to it in
// place, unless only the counts differ.
func TestVersions_InPlace(t *testing.T) {
	for _, tc := range []struct {
		status   string
		priority int
		want     []string
	}{
		{structs.DeploymentStatusRunning, 60, []string{}},
		{structs.DeploymentStatusFailed, 60, []string{"version/failed"}},
		{structs.DeploymentStatusFailed, 0, []string{}},
	} {
		w := newWorld(t, plain)
		version := func(v uint64) *structs.Job {
			j := *w.job
			j.Version = v
			return &j
		}
		w.a0.Job, w.a1.Job = version(1), version(1)
		current := version(3)
		if tc.priority > 0 {
			current.Priority = tc.priority
		}
		d := structs.NewDeployment(current, 50)
		d.Status, d.TaskGroups["g"] = tc.status, &structs.DeploymentState{}
		w.Deployments = []*structs.Deployment{d}
		before, after := *w.Cluster, *w.Cluster
		updated := *w.a0
		updated.Job = current
		after.Allocs = slices.Clone(before.Allocs)
		after.Allocs[slices.Index(after.Allocs, w.a0)] = &updated
		must.Eq(t, tc.want, kinds(check.Versions(&before, &after, current)), must.Sprint(tc.status, tc.priority))
	}
}

// g[0] and g[1] run with version 1, and version 3 is the current one. g[2] is placed with some
// version. It has to be the current one, or the one that serves while the canaries of the
// current one are not promoted or when its deployment failed, and its deployment one of the
// same version.
func TestVersions(t *testing.T) {
	promoted := &structs.DeploymentState{DesiredCanaries: 1, Promoted: true}
	waits, none := &structs.DeploymentState{DesiredCanaries: 1}, &structs.DeploymentState{}
	type states map[uint64]*structs.DeploymentState
	for name, c := range map[string]struct {
		deployments states
		sameTasks   bool // versions 1 to 3 have the same ones
		nothingRan  bool
		failed      []uint64 // the versions whose deployment failed
		placed      uint64
		canary      bool
		of          uint64 // the version of its deployment, 0 for none
		want        []string
	}{
		"nothing holds the current one":   {placed: 3, want: []string{}},
		"an older one without a reason":   {placed: 1, want: []string{"version/older"}},
		"no canaries":                     {deployments: states{3: none}, placed: 3, of: 3, want: []string{}},
		"promoted":                        {deployments: states{3: promoted}, placed: 3, of: 3, want: []string{}},
		"promoted, an older one":          {deployments: states{3: promoted}, placed: 1, want: []string{"version/older"}},
		"canaries wait":                   {deployments: states{3: waits}, placed: 1, want: []string{}},
		"canaries wait, the current":      {deployments: states{3: waits}, placed: 3, want: []string{"version/unpromoted"}},
		"the current, the same tasks":     {deployments: states{3: waits}, sameTasks: true, placed: 3, want: []string{}},
		"the current, nothing else ran":   {deployments: states{3: waits}, nothingRan: true, placed: 3, want: []string{}},
		"a canary":                        {deployments: states{3: waits}, placed: 3, canary: true, of: 3, want: []string{}},
		"a canary of an older one":        {deployments: states{3: waits}, placed: 2, canary: true, want: []string{"version/canary"}},
		"one between waits too":           {deployments: states{2: waits, 3: waits}, placed: 2, want: []string{"version/older"}},
		"one between was promoted":        {deployments: states{2: promoted, 3: waits}, placed: 2, of: 2, want: []string{}},
		"the one before the promoted":     {deployments: states{2: promoted, 3: waits}, placed: 1, want: []string{"version/older"}},
		"in another deployment":           {deployments: states{2: promoted, 3: waits}, placed: 2, of: 3, want: []string{"version/deployment"}},
		"failed":                          {deployments: states{3: none}, failed: []uint64{3}, placed: 1, want: []string{}},
		"failed, the current":             {deployments: states{3: none}, failed: []uint64{3}, placed: 3, want: []string{"version/failed"}},
		"failed, the same tasks":          {deployments: states{3: none}, failed: []uint64{3}, sameTasks: true, placed: 3, want: []string{}},
		"failed after the promotion":      {deployments: states{3: promoted}, failed: []uint64{3}, placed: 3, want: []string{"version/failed"}},
		"failed, nothing else ran":        {deployments: states{3: none}, failed: []uint64{3}, nothingRan: true, placed: 3, want: []string{}},
		"canaries failed":                 {deployments: states{3: waits}, failed: []uint64{3}, placed: 1, want: []string{}},
		"canaries failed, the current":    {deployments: states{3: waits}, failed: []uint64{3}, placed: 3, want: []string{"version/unpromoted"}},
		"one between failed":              {deployments: states{2: none, 3: waits}, failed: []uint64{2}, placed: 2, want: []string{"version/older"}},
		"the one before the failed":       {deployments: states{2: none, 3: waits}, failed: []uint64{2}, placed: 1, want: []string{}},
		"only failed ones, canaries wait": {deployments: states{2: none, 3: waits}, failed: []uint64{2}, nothingRan: true, placed: 2, want: []string{}},
		"both failed":                     {deployments: states{2: none, 3: none}, failed: []uint64{2, 3}, placed: 2, want: []string{"version/older"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, plain)
			version := func(v uint64) *structs.Job {
				j := *w.job
				j.Version = v
				return &j
			}
			w.a0.Job, w.a1.Job = version(1), version(1)
			current := version(3)
			w.Jobs = []*structs.Job{current}
			if !c.sameTasks {
				w.NewWork = map[check.JobKey]map[string][]uint64{{Namespace: current.Namespace, ID: current.ID}: {"g": {0, 1, 2, 3}}}
			}
			for v, state := range c.deployments {
				d := structs.NewDeployment(version(v), 50)
				d.ID, d.TaskGroups["g"] = string(rune('0'+v)), state
				if slices.Contains(c.failed, v) {
					d.Status = structs.DeploymentStatusFailed
				}
				w.Deployments = append(w.Deployments, d)
			}
			before, after := *w.Cluster, *w.Cluster
			if c.nothingRan {
				before.Allocs = nil
			}
			a := w.alloc(w.n0, 2)
			a.Job = version(c.placed)
			if c.of != 0 {
				a.DeploymentID = string(rune('0' + c.of))
			}
			if c.canary {
				a.DeploymentStatus = &structs.AllocDeploymentStatus{Canary: true}
			}
			after.Allocs = append(slices.Clone(before.Allocs), a)
			must.Eq(t, c.want, kinds(check.Versions(&before, &after, current)))
			must.SliceEmpty(t, check.Versions(&after, &after, current))

			// The same allocation was there, and comes into the deployment with an update
			outside := *a
			outside.DeploymentID = ""
			before.Allocs = append(slices.Clone(before.Allocs), &outside)
			want := slices.DeleteFunc(slices.Clone(c.want), func(kind string) bool { return kind != "version/deployment" })
			must.Eq(t, want, kinds(check.Versions(&before, &after, current)))
		})
	}
}
