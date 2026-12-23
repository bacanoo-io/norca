// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// The room that system jobs take of a new node: each such job starts there, mostly
// before the blocked work does. Only what is sure to run on the node is taken off, as
// work that is wrongly held to be too large would wait for ever, while a node too many
// is only one (demand_raised.go). A sysbatch job ends, so it takes no room.
//
// While the group has no node, nobody knows even whether its nodes have the driver of the
// system job. Then the job takes room, but work that fits only without it gets one node to
// try (needsBareNode), and that node tells the rest.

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
	g.room = g.size
	for _, w := range all {
		if !g.surelyRuns(w) {
			continue
		}
		g.system = append(g.system, w.tg)
		g.systemExclusive = append(g.systemExclusive, ExclusiveKeys(w.job, w.tg)...)
		count := float64(w.tg.Count)
		size := structs.TaskGroupQuotaResources(w.tg, 0)
		cores := 0
		for _, task := range w.tg.Tasks {
			if task.Resources != nil {
				cores += task.Resources.Cores
			}
		}
		g.room.CPU -= count * (float64(size.CPU) + float64(cores)*g.coreMHz)
		g.room.Memory -= count * float64(size.MemoryMB)
		if w.tg.EphemeralDisk != nil {
			g.room.Disk -= count * float64(w.tg.EphemeralDisk.SizeMB)
		}
	}
}

// besideSystem says in an event that the room is not the whole node.
func (g *demandGroup) besideSystem() string {
	if len(g.system) == 0 {
		return ""
	}
	return " beside the system jobs"
}

// needsBareNode reports whether the allocation fits a node of the group only when the
// system jobs do not run there, while the group has no node that tells.
func (g *demandGroup) needsBareNode(u Unplaced) bool {
	return len(g.members) == 0 && (haveCommon(u.Exclusive, g.systemExclusive) || !g.sized(u).fits(g.room))
}

// surelyRuns reports whether a system job runs on each new node of the group. The
// newest node of the group tells what they are like. Without one only the datacenter,
// the pool and the class are known, and the driver is taken to be there. Whether the
// volume of a plugin or of one allocation can be had there is never known.
func (g *demandGroup) surelyRuns(w systemWork) bool {
	node := &structs.Node{Datacenter: g.dc, NodePool: g.pool, NodeClass: g.class}
	if !node.IsInPool(w.job.NodePool) || !node.IsInAnyDC(w.job.Datacenters) {
		return false
	}
	for _, volume := range w.tg.Volumes {
		if volume.Type != structs.VolumeTypeHost || volume.PerAlloc {
			return false
		}
	}
	if len(g.members) == 0 {
		node.NodeResources = &structs.NodeResources{Networks: structs.Networks{{Mode: "host"}}}
		return knownWithoutNode(w) && meetsAll(node, w)
	}
	node = g.members[0]
	for _, task := range w.tg.Tasks {
		if driver := node.Drivers[task.Driver]; driver == nil || !driver.Detected {
			return false
		}
	}
	return meetsAll(node, w)
}

func meetsAll(node *structs.Node, w systemWork) bool {
	meets, isKnown := scheduler.NodeKindMeets(node, w.job, w.tg)
	return meets && isKnown && scheduler.NodeKindSuffices(node, w.tg)
}

// knownWithoutNode reports whether all constraints of the work are about what a node
// group says of its nodes.
func knownWithoutNode(w systemWork) bool {
	known := func(list []*structs.Constraint) bool {
		for _, c := range list {
			for _, target := range []string{c.LTarget, c.RTarget} {
				switch target {
				case "${node.datacenter}", "${node.pool}", "${node.class}":
				default:
					if strings.HasPrefix(target, "${") {
						return false
					}
				}
			}
		}
		return true
	}
	isKnown := known(w.job.Constraints) && known(w.tg.Constraints)
	for _, task := range w.tg.Tasks {
		isKnown = isKnown && known(task.Constraints)
	}
	return isKnown
}
