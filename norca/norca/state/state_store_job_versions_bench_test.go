// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BenchmarkUpsertJob_CanariesManyDeployments registers a version with a canary of a job that has many
// deployments: none of them is collected within an hour.
func BenchmarkUpsertJob_CanariesManyDeployments(b *testing.B) {
	for _, groups := range []int{1, 20} {
		for _, deployments := range []int{10, 100, 500} {
			b.Run(fmt.Sprintf("%d groups, %d deployments", groups, deployments), func(b *testing.B) {
				store, index := TestStateStore(b), uint64(100)
				job := mock.Job()
				first := job.TaskGroups[0]
				job.TaskGroups = nil
				for i := range groups {
					tg := first.Copy()
					tg.Name, tg.Update = fmt.Sprint("g", i), structs.DefaultUpdateStrategy.Copy()
					tg.Update.Canary = 1
					job.TaskGroups = append(job.TaskGroups, tg)
				}
				must.NoError(b, store.UpsertJob(structs.MsgTypeTestSetup, index, nil, job))
				for i := range deployments {
					index++
					d := structs.NewDeployment(job, 50)
					d.JobCreateIndex, d.JobVersion = 100, uint64(i)
					for _, tg := range job.TaskGroups {
						d.TaskGroups[tg.Name] = &structs.DeploymentState{DesiredCanaries: 1, DesiredTotal: 1}
					}
					must.NoError(b, store.UpsertDeployment(index, d))
				}
				n := 0
				next := func() {
					n++
					index++
					up := job.Copy()
					up.Meta = map[string]string{"n": fmt.Sprint(n)}
					must.NoError(b, store.UpsertJob(structs.MsgTypeTestSetup, index, nil, up))
				}
				for range 7 {
					next()
				}
				for b.Loop() {
					next()
				}
			})
		}
	}
}

// BenchmarkUpsertDeployment_Groups writes a deployment again, as with each change of the health
// of an allocation. The index by group has an entry for each one that serves.
func BenchmarkUpsertDeployment_Groups(b *testing.B) {
	for _, groups := range []int{1, 20} {
		b.Run(fmt.Sprintf("%d groups", groups), func(b *testing.B) {
			store, index, job := TestStateStore(b), uint64(100), mock.Job()
			must.NoError(b, store.UpsertJob(structs.MsgTypeTestSetup, index, nil, job))
			d := structs.NewDeployment(job, 50)
			for i := range groups {
				d.TaskGroups[fmt.Sprint("g", i)] = &structs.DeploymentState{DesiredTotal: 1}
			}
			for b.Loop() {
				index++
				must.NoError(b, store.UpsertDeployment(index, d.Copy()))
			}
		})
	}
}
