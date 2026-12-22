// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// TestNewState checks that the clusters that no scheduler made are correct, are
// the same for the same seed, and are not empty.
func TestNewState(t *testing.T) {
	cfg := DefaultConfig()
	live, ended, cores, devices, ports := 0, 0, 0, 0, 0
	for seed := range uint64(200) {
		s := NewState(t, seed, cfg)
		c, err := Load(s.Store)
		must.NoError(t, err)
		must.Len(t, len(c.Allocs), s.Allocs)

		empty := *c
		empty.Allocs = nil
		must.SliceEmpty(t, check.Overcommit(c), must.Sprintf("seed %d", seed))
		must.SliceEmpty(t, check.Quota(c), must.Sprintf("seed %d", seed))
		must.SliceEmpty(t, check.QuotaGrowth(&empty, c), must.Sprintf("seed %d", seed))
		for _, j := range s.Jobs {
			must.SliceEmpty(t, check.Counts(c, j.Namespace, j.ID), must.Sprintf("seed %d", seed))
		}
		for _, v := range check.Placements(&empty, c, nil) {
			// The neighbours were right when each was placed
			must.Eq(t, "neighbours", v.Check, must.Sprintf("seed %d: %s", seed, v))
		}

		again := NewState(t, seed, cfg)
		must.Len(t, len(s.Allocs), again.Allocs)
		for i, a := range s.Allocs {
			must.Eq(t, a.ID+a.NodeID+a.ClientStatus, again.Allocs[i].ID+again.Allocs[i].NodeID+again.Allocs[i].ClientStatus)
			if !check.Live(a) {
				ended++
				continue
			}
			live++
			ports += len(a.AllocatedResources.Shared.Ports)
			for _, task := range a.AllocatedResources.Tasks {
				cores += len(task.Cpu.ReservedCores)
				devices += len(task.Devices)
			}
		}
	}
	for name, n := range map[string]int{"live": live, "ended": ended, "cores": cores, "devices": devices, "ports": ports} {
		must.Positive(t, n, must.Sprintf("no %s in any state", name))
	}
}

// TestReplay runs the scheduler on such a state several times: P1 for a job of
// one group without devices, for which no open finding applies.
func TestReplay(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Shape = SingleGroup
	for seed := range uint64(100) {
		s := NewState(t, seed, cfg)
		snap, err := s.Store.Snapshot()
		must.NoError(t, err)
		for _, j := range s.Jobs {
			eval := &structs.Evaluation{
				ID: ID("eval", seed, j.ID), Namespace: j.Namespace, JobID: j.ID, Type: j.Type, Priority: j.Priority,
				TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending,
			}
			must.SliceEmpty(t, Replay(snap, eval, 10, nil), must.Sprintf("seed %d", seed))
		}
	}
}
