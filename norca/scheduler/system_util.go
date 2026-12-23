// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

// The structs and helpers in this file are split out of scheduler_system.go and
// shared by the system and sysbatch scheduler. No code in the generic scheduler
// or reconciler should use anything here! If you need something here for
// service/batch jobs, double-check it's safe to use for all scheduler types
// before moving it into util.go

import (
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// systemTaskGroups holds the allocations a system or sysbatch job requires on
// each of its nodes.
type systemTaskGroups struct {
	// order has the group and index of each allocation (Allocation.GroupIndex), in
	// the order of the groups in the job.
	order []string

	// allocs maps each of them to the group, and to the name of a new allocation.
	allocs map[string]allocTuple
}

// materializeSystemTaskGroups is used to materialize all the task groups
// a system or sysbatch job requires.
func materializeSystemTaskGroups(job *structs.Job) systemTaskGroups {
	out := systemTaskGroups{allocs: make(map[string]allocTuple)}
	if job.Stopped() {
		return out
	}

	for _, tg := range job.TaskGroups {
		for i := 0; i < tg.Count; i++ {
			name := structs.AllocName(job.Name, tg.Name, uint(i))
			groupIndex := tg.Name + structs.AllocSuffix(name)
			out.order = append(out.order, groupIndex)
			out.allocs[groupIndex] = allocTuple{Name: name, TaskGroup: tg}
		}
	}
	return out
}

// diffSystemAllocsForNode is used to do a set difference between the target allocations
// and the existing allocations for a particular node. This returns 8 sets of results,
// the list of named task groups that need to be placed (no existing allocation), the
// allocations that need to be updated (job definition is newer), allocs that
// need to be migrated (node is draining), the allocs that need to be evicted
// (no longer required), those that should be ignored, those that are lost
// that need to be replaced (running on a lost node), those that are running on
// a disconnected node but may resume, and those that may still be running on
// a node that has resumed reconnected.
func diffSystemAllocsForNode(
	job *structs.Job, // job whose allocs are going to be diff-ed
	nodeID string,
	eligibleNodes map[string]*structs.Node,
	notReadyNodes map[string]struct{}, // nodes that are not ready, e.g. draining
	taintedNodes map[string]*structs.Node, // nodes which are down (by node id)
	required systemTaskGroups, // allocations that must exist
	allocs []*structs.Allocation, // non-terminal allocations that exist
	terminal structs.TerminalByNodeByName, // latest terminal allocations (by node, id)
	serverSupportsDisconnectedClients bool, // flag indicating whether to apply disconnected client logic
	now time.Time, // the time of the evaluation
) *diffResult {
	result := new(diffResult)

	// takesWork is whether the node is one on which the job may start allocations
	_, tainted := taintedNodes[nodeID]
	_, eligible := eligibleNodes[nodeID]
	takesWork := eligible && !tainted

	// (Norca) An allocation of a system job that is stopped or lost is replaced when its
	// node still takes work. One of a sysbatch job runs until it ends or is stopped.
	replaceStopped := takesWork && job.Type == structs.JobTypeSystem

	// Scan the existing updates
	existing := make(map[string]struct{}) // set of groups and indexes
	for _, exist := range allocs {
		// Index the existing node
		groupIndex := exist.GroupIndex()
		existing[groupIndex] = struct{}{}

		// Check for the definition in the required set
		req, ok := required.allocs[groupIndex]
		name, tg := req.Name, req.TaskGroup

		// If not required, we stop the alloc
		if !ok {
			result.stop = append(result.stop, allocTuple{Name: exist.Name, Alloc: exist})
			continue
		}

		supportsDisconnectedClients := exist.SupportsDisconnectedClients(serverSupportsDisconnectedClients)

		reconnect := false
		expired := false

		// Only compute reconnect for unknown and running since they need to go
		// through the reconnect process.
		if supportsDisconnectedClients &&
			(exist.ClientStatus == structs.AllocClientStatusUnknown ||
				exist.ClientStatus == structs.AllocClientStatusRunning) {
			reconnect = exist.NeedsToReconnect()
			if reconnect {
				expired = exist.Expired(now)
			}
		}

		// If we have been marked for migration and aren't terminal, migrate
		if !exist.TerminalStatus() && exist.DesiredTransition.ShouldMigrate() {
			result.migrate = append(result.migrate, allocTuple{
				Name:      name,
				TaskGroup: tg,
				Alloc:     exist,
			})
			if replaceStopped {
				result.place = append(result.place, replacementOfStopped(name, tg, exist))
			}
			continue
		}

		// If we are a sysbatch job and terminal, ignore (or stop?) the alloc
		if job.Type == structs.JobTypeSysBatch && exist.TerminalStatus() {
			result.ignore = append(result.ignore, allocTuple{
				Name:      name,
				TaskGroup: tg,
				Alloc:     exist,
			})
			continue
		}

		// Expired unknown allocs are lost. Expired checks that status is unknown.
		if supportsDisconnectedClients && expired {
			result.lost = append(result.lost, allocTuple{
				Name:      name,
				TaskGroup: tg,
				Alloc:     exist,
			})
			// The node can be back while its client did not report yet
			if replaceStopped {
				result.place = append(result.place, replacementOfStopped(name, tg, exist))
			}
			continue
		}

		// Ignore unknown allocs that we want to reconnect eventually.
		if supportsDisconnectedClients &&
			exist.ClientStatus == structs.AllocClientStatusUnknown &&
			exist.DesiredStatus == structs.AllocDesiredStatusRun {
			result.ignore = append(result.ignore, allocTuple{
				Name:      name,
				TaskGroup: tg,
				Alloc:     exist,
			})
			continue
		}

		node, nodeIsTainted := taintedNodes[exist.NodeID]

		// If we are on a tainted node, we must migrate if we are a service or
		// if the batch allocation did not finish
		if nodeIsTainted {
			// If the job is batch and finished successfully, the fact that the
			// node is tainted does not mean it should be migrated or marked as
			// lost as the work was already successfully finished. However for
			// service/system jobs, tasks should never complete. The check of
			// batch type, defends against client bugs.
			if exist.Job.Type == structs.JobTypeSysBatch && exist.RanSuccessfully() {
				goto IGNORE
			}

			// Filter running allocs on a node that is disconnected to be marked as unknown.
			if node != nil &&
				supportsDisconnectedClients &&
				node.Status == structs.NodeStatusDisconnected &&
				exist.ClientStatus == structs.AllocClientStatusRunning {

				disconnect := exist.Copy()
				disconnect.ClientStatus = structs.AllocClientStatusUnknown
				disconnect.AppendState(structs.AllocStateFieldClientStatus, structs.AllocClientStatusUnknown)
				// (Norca) The time from which its follow-up evaluation counts
				disconnect.AllocStates[len(disconnect.AllocStates)-1].Time = now.UTC()
				disconnect.ClientDescription = allocUnknown
				result.disconnecting = append(result.disconnecting, allocTuple{
					Name:      name,
					TaskGroup: tg,
					Alloc:     disconnect,
				})
				continue
			}

			if !exist.TerminalStatus() && (node == nil || node.TerminalStatus()) {
				result.lost = append(result.lost, allocTuple{
					Name:      name,
					TaskGroup: tg,
					Alloc:     exist,
				})
			} else {
				goto IGNORE
			}

			continue
		}

		// For an existing allocation, if the nodeID is no longer
		// eligible, the diff should be ignored
		if _, ineligible := notReadyNodes[nodeID]; ineligible {
			goto KEEP
		}

		// Existing allocations on nodes that are no longer targeted
		// should be stopped
		if _, eligible := eligibleNodes[nodeID]; !eligible {
			result.stop = append(result.stop, allocTuple{
				Name:      name,
				TaskGroup: tg,
				Alloc:     exist,
			})
			continue
		}

		// If the definition is updated we need to update
		if job.JobModifyIndex != exist.Job.JobModifyIndex {
			if reconnect {
				exist = reconnected(exist)
			}
			result.update = append(result.update, allocTuple{
				Name:      name,
				TaskGroup: tg,
				Alloc:     exist,
			})
			continue
		}

	KEEP:
		// The allocation stays as it is, in its version. When its client is back
		// after it was disconnected, that is recorded.
		if reconnect {
			result.reconnecting = append(result.reconnecting, allocTuple{
				Name:      name,
				TaskGroup: tg,
				Alloc:     reconnected(exist),
			})
			continue
		}

	IGNORE:
		result.ignore = append(result.ignore, allocTuple{
			Name:      name,
			TaskGroup: tg,
			Alloc:     exist,
		})
	}

	// Scan the required groups
	for _, groupIndex := range required.order {
		name, tg := required.allocs[groupIndex].Name, required.allocs[groupIndex].TaskGroup

		// Check for an existing allocation
		if _, ok := existing[groupIndex]; !ok {

			// Check for a terminal sysbatch allocation, which should be not placed
			// again unless the job has been updated.
			if job.Type == structs.JobTypeSysBatch {
				if alloc, termExists := terminal.Get(nodeID, groupIndex); termExists {
					// the alloc is terminal, but now the job has been updated
					if job.JobModifyIndex != alloc.Job.JobModifyIndex {
						// (Norca) A node that takes no new work does not run
						// the new version, and nothing waits for it there.
						if takesWork {
							result.update = append(result.update, allocTuple{
								Name:      name,
								TaskGroup: tg,
								Alloc:     alloc,
							})
						}
					} else {
						// alloc is terminal and job unchanged, leave it alone
						result.ignore = append(result.ignore, allocTuple{
							Name:      name,
							TaskGroup: tg,
							Alloc:     alloc,
						})
					}
					continue
				}
			}

			// Require a placement if no existing allocation. If there
			// is an existing allocation, we would have checked for a potential
			// update or ignore above. Ignore placements for tainted or
			// ineligible nodes

			// Tainted and ineligible nodes for a non existing alloc
			// should be filtered out and not count towards ignore or place
			if !takesWork {
				continue
			}

			termOnNode, _ := terminal.Get(nodeID, groupIndex)
			allocTuple := allocTuple{
				Name:      name,
				TaskGroup: tg,
				Alloc:     termOnNode,
			}

			// If the new allocation isn't annotated with a previous allocation
			// or if the previous allocation isn't from the same node then we
			// annotate the allocTuple with a new Allocation
			if allocTuple.Alloc == nil || allocTuple.Alloc.NodeID != nodeID {
				allocTuple.Alloc = &structs.Allocation{NodeID: nodeID}
			}

			result.place = append(result.place, allocTuple)
		}
	}
	return result
}

// replacementOfStopped returns the placement that replaces an allocation the plan stops for
// another reason than an update (Norca). It is made in the same evaluation, as for service
// jobs: no other one follows when the client has ended the old allocation.
func replacementOfStopped(name string, tg *structs.TaskGroup, alloc *structs.Allocation) allocTuple {
	stopped := new(structs.Allocation)
	*stopped = *alloc
	stopped.DesiredStatus = structs.AllocDesiredStatusStop
	return allocTuple{Name: name, TaskGroup: tg, Alloc: stopped}
}

// reconnected returns a copy of an allocation whose client is back, with the state that
// tells the next evaluations so.
func reconnected(alloc *structs.Allocation) *structs.Allocation {
	back := alloc.CopySkipJob()
	back.AppendState(structs.AllocStateFieldClientStatus, alloc.ClientStatus)
	back.FollowupEvalID = "" // (Norca) Nothing waits for its client
	return back
}

// diffSystemAllocs is like diffSystemAllocsForNode however, the allocations in the
// diffResult contain the specific nodeID they should be allocated on. They are
// in the order of the ready nodes, followed by the other nodes by ID.
func diffSystemAllocs(
	job *structs.Job, // jobs whose allocations are going to be diff-ed
	readyNodes []*structs.Node, // list of nodes in the ready state
	notReadyNodes map[string]struct{}, // list of nodes in DC but not ready, e.g. draining
	taintedNodes map[string]*structs.Node, // nodes which are down or drain mode (by node id)
	allocs []*structs.Allocation, // non-terminal allocations
	terminal structs.TerminalByNodeByName, // latest terminal allocations (by node id)
	serverSupportsDisconnectedClients bool, // flag indicating whether to apply disconnected client logic
	now time.Time, // the time of the evaluation
) *diffResult {

	// Build a mapping of nodes to all their allocs.
	nodeAllocs := make(map[string][]*structs.Allocation, len(allocs))
	for _, alloc := range allocs {
		nodeAllocs[alloc.NodeID] = append(nodeAllocs[alloc.NodeID], alloc)
	}

	eligibleNodes := make(map[string]*structs.Node, len(readyNodes))
	nodeIDs := make([]string, 0, len(readyNodes))
	for _, node := range readyNodes {
		eligibleNodes[node.ID] = node
		nodeIDs = append(nodeIDs, node.ID)
	}
	for nodeID := range nodeAllocs {
		if _, ok := eligibleNodes[nodeID]; !ok {
			nodeIDs = append(nodeIDs, nodeID)
		}
	}
	slices.Sort(nodeIDs[len(readyNodes):])

	// Create the required task groups.
	required := materializeSystemTaskGroups(job)

	result := new(diffResult)
	for _, nodeID := range nodeIDs {
		diff := diffSystemAllocsForNode(job, nodeID, eligibleNodes, notReadyNodes, taintedNodes, required, nodeAllocs[nodeID], terminal, serverSupportsDisconnectedClients, now)
		result.Append(diff)
	}

	return result
}

// evictAndPlace is used to mark allocations for evicts and add them to the
// placement queue. evictAndPlace modifies both the diffResult and the
// limit. It returns true if the limit has been reached.
// groupsKeepingAllocs returns the names of the task groups that have an
// allocation in one of the lists (Norca). The system scheduler passes the
// allocations an evaluation leaves on their nodes: the ignored ones, the
// disconnecting ones, the ones updated in place, and the updates the rolling
// limit holds back. A group in the result runs somewhere, so the nodes its
// constraints filter out are not a failed placement of the group.
func groupsKeepingAllocs(lists ...[]allocTuple) map[string]struct{} {
	groups := make(map[string]struct{})
	for _, list := range lists {
		for _, tuple := range list {
			if tuple.Alloc != nil {
				groups[tuple.Alloc.TaskGroup] = struct{}{}
			}
		}
	}
	return groups
}

func evictAndPlace(ctx Context, diff *diffResult, allocs []allocTuple, desc string, limit *int) bool {
	n := len(allocs)
	for i := 0; i < n && i < *limit; i++ {
		a := allocs[i]
		// A finished allocation of a sysbatch job is an update until its
		// replacement is placed. It is stopped once, not in every evaluation.
		if !a.Alloc.ServerTerminalStatus() {
			ctx.Plan().AppendStoppedAlloc(a.Alloc, desc, "", "")
		}
		diff.place = append(diff.place, a)
	}
	if n <= *limit {
		*limit -= n
		return false
	}
	*limit = 0
	return true
}
