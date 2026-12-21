// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestJobRebalanceHook_Warnings(t *testing.T) {
	ci.Parallel(t)

	static := []structs.Port{{Label: "http", Value: 8080}}
	group := func(count int, mutate func(tg *structs.TaskGroup)) *structs.TaskGroup {
		tg := &structs.TaskGroup{
			Name:    "web",
			Count:   count,
			Migrate: &structs.MigrateStrategy{Rebalance: true},
			Tasks:   []*structs.Task{{Name: "t", Resources: &structs.Resources{}}},
		}
		if mutate != nil {
			mutate(tg)
		}
		return tg
	}

	const prefix = `group "web": migrate.rebalance `
	cases := []struct {
		name string
		tg   *structs.TaskGroup
		want string
	}{
		{"count 1 without budget", group(1, nil),
			prefix + "with count = 1 and no disruption budget: a rebalance stops the only allocation before its replacement runs"},
		{"sticky disk", group(3, func(tg *structs.TaskGroup) { tg.EphemeralDisk = &structs.EphemeralDisk{Sticky: true} }),
			prefix + "with a sticky ephemeral disk that does not migrate: the rebalancer never moves this group"},
		{"group static port", group(3, func(tg *structs.TaskGroup) { tg.Networks = structs.Networks{{ReservedPorts: static}} }),
			prefix + "with static ports: the rebalancer never moves this group"},
		{"task static port", group(3, func(tg *structs.TaskGroup) {
			tg.Tasks[0].Resources.Networks = structs.Networks{{ReservedPorts: static}}
		}),
			prefix + "with static ports: the rebalancer never moves this group"},
		{"devices", group(3, func(tg *structs.TaskGroup) {
			tg.Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "gpu"}}
		}),
			prefix + "with devices: the rebalancer never moves this group"},
		{"host volume", group(3, func(tg *structs.TaskGroup) {
			tg.Volumes = map[string]*structs.VolumeRequest{"v": {Type: structs.VolumeTypeHost}}
		}),
			prefix + "with host volumes: the rebalancer never moves this group"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			warnings, err := jobRebalanceHook{}.Validate(&structs.Job{TaskGroups: []*structs.TaskGroup{tc.tg}})
			must.NoError(t, err)
			must.Len(t, 1, warnings)
			must.EqError(t, warnings[0], tc.want)
		})
	}

	t.Run("no opt-in", func(t *testing.T) {
		tg := group(1, nil)
		tg.Migrate.Rebalance = false
		warnings, err := jobRebalanceHook{}.Validate(&structs.Job{TaskGroups: []*structs.TaskGroup{tg}})
		must.NoError(t, err)
		must.Len(t, 0, warnings)
	})

	t.Run("count 1 with a budget", func(t *testing.T) {
		tg := group(1, func(tg *structs.TaskGroup) { tg.Disruption = &structs.DisruptionBudget{MaxUnavailable: "1"} })
		warnings, err := jobRebalanceHook{}.Validate(&structs.Job{TaskGroups: []*structs.TaskGroup{tg}})
		must.NoError(t, err)
		must.Len(t, 0, warnings)
	})

	t.Run("opt-in without pins", func(t *testing.T) {
		warnings, err := jobRebalanceHook{}.Validate(&structs.Job{TaskGroups: []*structs.TaskGroup{group(3, nil)}})
		must.NoError(t, err)
		must.Len(t, 0, warnings)
	})

	t.Run("name", func(t *testing.T) {
		must.Eq(t, "rebalance", jobRebalanceHook{}.Name())
	})
}
