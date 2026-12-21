// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestMigrateTransition(t *testing.T) {
	ci.Parallel(t)

	drainingNode := func(accessor, scope string) *structs.Node {
		return &structs.Node{
			ID:            "n1",
			Datacenter:    "dc1",
			DrainStrategy: &structs.DrainStrategy{},
			LastDrain: &structs.DrainMetadata{
				AccessorID: accessor,
				Meta:       map[string]string{structs.DrainMetaRebalanceScope: scope},
			},
		}
	}
	job := func(scope string) *structs.Job {
		return &structs.Job{
			Type: structs.JobTypeService,
			TaskGroups: []*structs.TaskGroup{{
				Name:    "web",
				Migrate: &structs.MigrateStrategy{Rebalance: true, RebalanceScope: scope},
			}},
		}
	}
	alloc := func(j *structs.Job) *structs.Allocation {
		return &structs.Allocation{ID: "a1", TaskGroup: "web", Job: j}
	}

	cases := []struct {
		name    string
		node    *structs.Node
		alloc   *structs.Allocation
		current *structs.Job
		wantDC  string
	}{
		{
			name:    "rebalance drain in the datacenter",
			node:    drainingNode("rebalancer", "datacenter"),
			alloc:   alloc(job("")),
			current: job(""),
			wantDC:  "dc1",
		},
		{
			name:    "rebalance drain in the region",
			node:    drainingNode("rebalancer", "region"),
			alloc:   alloc(job("")),
			current: job(""),
		},
		{
			name:    "region drain of a group narrowed in the version of the alloc",
			node:    drainingNode("rebalancer", "region"),
			alloc:   alloc(job("datacenter")),
			current: job(""),
			wantDC:  "dc1",
		},
		{
			name:    "region drain of a group narrowed only in the current version",
			node:    drainingNode("rebalancer", "region"),
			alloc:   alloc(job("")),
			current: job("datacenter"),
			wantDC:  "dc1",
		},
		{
			name:    "operator drain with the rebalance meta",
			node:    drainingNode("ops", "datacenter"),
			alloc:   alloc(job("datacenter")),
			current: job("datacenter"),
		},
		{
			name:    "drain with ACLs off",
			node:    drainingNode("", "datacenter"),
			alloc:   alloc(job("datacenter")),
			current: job("datacenter"),
		},
		{
			name:   "rebalance drain of a purged job",
			node:   drainingNode("rebalancer", "datacenter"),
			alloc:  alloc(job("")),
			wantDC: "dc1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := migrateTransition(tc.node, tc.alloc, tc.current)
			must.True(t, got.ShouldMigrate())
			must.Nil(t, got.MigrateNode)

			dc, _ := got.MigrateHint()
			must.Eq(t, tc.wantDC, dc)
			if tc.wantDC == "" {
				must.Nil(t, got.MigrateDatacenter)
			}
		})
	}
}
