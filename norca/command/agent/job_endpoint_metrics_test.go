// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"testing"
	"time"

	api "github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestJobs_ApiTgToStructsTG_Metrics(t *testing.T) {
	ci.Parallel(t)

	convert := func(m *api.TaskGroupMetrics) *structs.TaskGroup {
		job := &api.Job{ID: pointer.Of("j"), Name: pointer.Of("j"), Type: pointer.Of("service")}
		g := api.NewTaskGroup("g", 1)
		g.Metrics = m
		g.Tasks = []*api.Task{{Name: "t", Driver: "raw_exec"}}
		job.TaskGroups = []*api.TaskGroup{g}
		job.Canonicalize()

		sj := ApiJobToStructJob(job)
		return sj.TaskGroups[0]
	}

	// Every field is converted.
	tg := convert(&api.TaskGroupMetrics{
		Port:     "http",
		Path:     pointer.Of("/m"),
		Format:   pointer.Of("json"),
		Interval: pointer.Of(10 * time.Second),
		Include:  []string{"a", "b"},
	})
	must.Eq(t, &structs.TaskGroupMetrics{
		Port: "http", Path: "/m", Format: "json", Interval: 10 * time.Second, Include: []string{"a", "b"},
	}, tg.Metrics)

	// A nil interval is 0 and the defaults of the api are carried over.
	tg = convert(&api.TaskGroupMetrics{Port: "http", Include: []string{"a"}})
	must.Eq(t, &structs.TaskGroupMetrics{
		Port: "http", Path: "/metrics", Format: "prometheus", Include: []string{"a"},
	}, tg.Metrics)

	// No block, no metrics.
	tg = convert(nil)
	must.Nil(t, tg.Metrics)
}

func TestJobs_ApiTgToStructsTG_MigrateRebalance(t *testing.T) {
	ci.Parallel(t)

	convert := func(m *api.MigrateStrategy) *structs.TaskGroup {
		job := &api.Job{ID: pointer.Of("j"), Name: pointer.Of("j"), Type: pointer.Of("service")}
		g := api.NewTaskGroup("g", 1)
		g.Migrate = m
		g.Tasks = []*api.Task{{Name: "t", Driver: "raw_exec"}}
		job.TaskGroups = []*api.TaskGroup{g}
		job.Canonicalize()

		return ApiJobToStructJob(job).TaskGroups[0]
	}

	tg := convert(&api.MigrateStrategy{Rebalance: pointer.Of(true), RebalanceScope: pointer.Of("datacenter")})
	must.True(t, tg.Migrate.Rebalance)
	must.Eq(t, "datacenter", tg.Migrate.RebalanceScope)

	tg = convert(&api.MigrateStrategy{Rebalance: pointer.Of(true)})
	must.True(t, tg.Migrate.Rebalance)
	must.Eq(t, "", tg.Migrate.RebalanceScope)

	tg = convert(nil)
	must.False(t, tg.Migrate.Rebalance)
}
