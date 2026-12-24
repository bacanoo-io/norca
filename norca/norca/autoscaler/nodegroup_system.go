// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// The room that system jobs take of a new node: each such job starts there, mostly
// before the blocked work does. Only what is sure to run on the node is taken off, as
// work that is wrongly held to be too large would wait for ever, while a node too many
// is only one (demand_raised.go). A sysbatch job ends, so it takes no room. Work gets
// nodes only in a group that has one, so there is always a node that tells.

// systemWork is a task group of a system job.
type systemWork struct {
	job *structs.Job
	tg  *structs.TaskGroup
}

// readSystemWork returns the task groups of the system jobs that run now.
func readSystemWork(store *state.StateStore) ([]systemWork, error) {
	iter, err := store.JobsByScheduler(nil, structs.JobTypeSystem)
	if err != nil {
		return nil, err
	}
	var out []systemWork
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		job := raw.(*structs.Job)
		if job.Stopped() || job.IsPeriodic() || job.IsParameterized() {
			continue
		}
		for _, tg := range job.TaskGroups {
			if tg.Count > 0 {
				out = append(out, systemWork{job, tg})
			}
		}
	}
	return out, nil
}

// takeSystemWork sets the room of a new node: its size without the system jobs.
func (g *demandGroup) takeSystemWork(all []systemWork) {
	g.mark = g.nodesMark(all)
	g.room = g.size
	for _, w := range all {
		if !g.surelyRuns(w) {
			continue
		}
		g.system = append(g.system, w.tg)
		g.systemExclusive = append(g.systemExclusive, ExclusiveKeys(w.job, w.tg)...)
		g.room = g.without(g.room, w.tg)
	}
}

// without returns what a system job leaves of the room.
func (g *demandGroup) without(room NodeSize, tg *structs.TaskGroup) NodeSize {
	count := float64(tg.Count)
	size := structs.TaskGroupQuotaResources(tg, 0)
	cores := 0
	for _, task := range tg.Tasks {
		if task.Resources != nil {
			cores += task.Resources.Cores
		}
	}
	room.CPU -= count * (float64(size.CPU) + float64(cores)*g.coreMHz)
	room.Memory -= count * float64(size.MemoryMB)
	if tg.EphemeralDisk != nil {
		room.Disk -= count * float64(tg.EphemeralDisk.SizeMB)
	}
	return room
}

// besideSystem says in an event that the room is not the whole node.
func (g *demandGroup) besideSystem() string {
	if len(g.system) == 0 {
		return ""
	}
	return " beside the system jobs"
}

// surelyRuns reports whether a system job runs on each new node of the group. The newest
// node of the group tells what they are like. Whether the volume of a plugin or of one
// allocation can be had there is never known.
func (g *demandGroup) surelyRuns(w systemWork) bool {
	node := &structs.Node{Datacenter: g.dc, NodePool: g.pool}
	if len(g.members) == 0 || !node.IsInPool(w.job.NodePool) || !node.IsInAnyDC(w.job.Datacenters) {
		return false
	}
	for _, volume := range w.tg.Volumes {
		if volume.Type != structs.VolumeTypeHost || volume.PerAlloc {
			return false
		}
	}
	node = g.members[0]
	for _, task := range w.tg.Tasks {
		if driver := node.Drivers[task.Driver]; driver == nil || !driver.Detected {
			return false
		}
	}
	meets, isKnown := scheduler.NodeKindMeets(node, w.job, w.tg)
	return meets && isKnown && scheduler.NodeKindSuffices(node, w.tg)
}
