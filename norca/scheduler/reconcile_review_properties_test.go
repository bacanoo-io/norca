// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// rvPropertySeed is the seed of the random states of this file. Each run of a
// property has the seed rvPropertySeed + number of the run; a failure prints
// it.
const rvPropertySeed = 20261222

// rvFingerprint returns what the results do, by names, so that two results
// can be compared.
func rvFingerprint(r *reconcileResults) string {
	var lines []string
	for _, p := range r.place {
		lines = append(lines, fmt.Sprintf("place %s canary=%t reschedule=%t lost=%t downgrade=%t outside=%t",
			p.name, p.canary, p.reschedule, p.lost, p.downgradeNonCanary, p.outsideDeployment))
	}
	for _, d := range r.destructiveUpdate {
		lines = append(lines, "destructive "+d.placeName)
	}
	for _, s := range r.stop {
		lines = append(lines, fmt.Sprintf("stop %s %s %s", s.alloc.Name, s.clientStatus, s.statusDescription))
	}
	for _, u := range r.deploymentUpdates {
		lines = append(lines, "deployment "+u.Status)
	}
	if r.deployment != nil {
		for name, s := range r.deployment.TaskGroups {
			lines = append(lines, fmt.Sprintf("deployment of %s total=%d canaries=%d", name, s.DesiredTotal, s.DesiredCanaries))
		}
	}
	for name, u := range r.desiredTGUpdates {
		lines = append(lines, fmt.Sprintf("desired %s %+v", name, *u))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// Every allocation is in exactly one set of filterByTainted, for every
// combination of its states and the states of its node.
func TestAllocSet_Review_TaintedSetsArePartition(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	nodeStates := []string{"untainted", "nil", structs.NodeStatusReady, structs.NodeStatusInit,
		structs.NodeStatusDown, structs.NodeStatusDisconnected}
	combinations := 0
	for _, maxDisconnect := range []bool{false, true} {
		job := rvJob(1)
		if maxDisconnect {
			job = rvJob(1, rvMaxDisconnect(time.Hour))
		}
		for _, client := range []string{structs.AllocClientStatusPending, structs.AllocClientStatusRunning,
			structs.AllocClientStatusComplete, structs.AllocClientStatusFailed, structs.AllocClientStatusLost,
			structs.AllocClientStatusUnknown} {
			for _, desired := range []string{structs.AllocDesiredStatusRun, structs.AllocDesiredStatusStop, structs.AllocDesiredStatusEvict} {
				for _, unknown := range []time.Duration{-1, time.Minute, time.Hour, 2 * time.Hour} {
					for _, migrate := range []bool{false, true} {
						for _, node := range nodeStates {
							a := rvAlloc(job, 0)
							if unknown >= 0 {
								rvUnknownSince(now.Add(-unknown))(a)
							}
							a.ClientStatus, a.DesiredStatus = client, desired
							if migrate {
								rvMigrating(a)
							}
							nodes := map[string]*structs.Node{}
							switch node {
							case "untainted":
							case "nil":
								nodes[a.NodeID] = nil
							default:
								nodes = rvNodes(node, a)
							}
							un, mi, lo, di, re, ig := allocSet{a.ID: a}.filterByTainted(nodes, true, now)
							must.Eq(t, 1, len(un)+len(mi)+len(lo)+len(di)+len(re)+len(ig),
								must.Sprintf("client %s desired %s unknown %v migrate %t node %s", client, desired, unknown, migrate, node))
							combinations++
						}
					}
				}
			}
		}
	}
	must.Eq(t, 2*6*3*4*2*6, combinations)
}

// rvRandomAllocs returns a random state of a group without a deployment:
// allocations that run, migrate, are lost or were stopped before, also with
// the same index. Left out, because an open finding makes the result random
// or wrong: failed ones (SR5-007, SR5-009), unknown ones (SR5-002, SR5-003),
// lost ones together with a scale down (SR5-008), and duplicates together
// with a scale down (SR5-008).
func rvRandomAllocs(rng *rand.Rand, job *structs.Job) (allocs, lost []*structs.Allocation) {
	count := job.TaskGroups[0].Count
	n := rng.Intn(13)
	index := 0
	for range n {
		a := rvAlloc(job, index)
		if n > count || rng.Intn(6) > 0 {
			index++
		}
		kind := rng.Intn(6)
		switch {
		case kind == 0:
			rvMigrating(a)
		case kind == 1 && n <= count:
			lost = append(lost, a)
		case kind == 2:
			a.DesiredStatus = structs.AllocDesiredStatusStop
			a.ClientStatus = structs.AllocClientStatusComplete
		}
		allocs = append(allocs, a)
	}
	return allocs, lost
}

// P1, P2, P5 and P9 for a group without a deployment. For each random state:
// 10 runs with the allocations in another order do the same; the annotations
// are not negative (they are unsigned, so a wrap would be huge); no allocation
// is stopped twice; after the results are applied count allocations run; and
// a second evaluation does nothing.
func TestReconciler_Review_RandomStatesConverge(t *testing.T) {
	ci.Parallel(t)
	for run := range int64(1000) {
		seed := rvPropertySeed + run
		rng := rand.New(rand.NewSource(seed))
		job := rvJob(rng.Intn(9))
		allocs, lost := rvRandomAllocs(rng, job)
		nodes := rvNodes(structs.NodeStatusDown, lost...)
		first := rvCase{job: job, allocs: allocs, nodes: nodes}.run(t)
		want := rvFingerprint(first)
		for range 9 {
			rng.Shuffle(len(allocs), func(i, j int) { allocs[i], allocs[j] = allocs[j], allocs[i] })
			must.Eq(t, want, rvFingerprint(rvCase{job: job, allocs: allocs, nodes: nodes}.run(t)), must.Sprintf("seed %d", seed))
		}
		u := first.desiredTGUpdates["web"]
		for _, v := range []uint64{u.Place, u.Stop, u.Migrate, u.Ignore, u.InPlaceUpdate, u.DestructiveUpdate, u.Canary} {
			must.LessEq(t, 100, v, must.Sprintf("seed %d: %+v", seed, u))
		}
		stopped := map[string]bool{}
		for _, s := range first.stop {
			must.False(t, stopped[s.alloc.ID], must.Sprintf("seed %d: %s is stopped twice", seed, s.alloc.Name))
			stopped[s.alloc.ID] = true
		}
		applied := rvApply(job, allocs, first)
		must.Len(t, job.TaskGroups[0].Count, rvRunning(applied), must.Sprintf("seed %d", seed))
		second := rvCase{job: job, allocs: applied, nodes: nodes}.run(t)
		must.Eq(t, 0, len(second.place)+len(second.stop)+len(second.destructiveUpdate),
			must.Sprintf("seed %d: the second evaluation does\n%s", seed, rvFingerprint(second)))
	}
}

// P2 over groups: exchanging the groups of a job changes nothing. The groups
// have random counts, update blocks and allocations of two versions; in-place
// updates are left out (SR5-024).
func TestReconciler_Review_GroupOrder(t *testing.T) {
	ci.Parallel(t)
	for run := range int64(200) {
		seed := rvPropertySeed + run
		rng := rand.New(rand.NewSource(seed))
		v1 := rvJob(1)
		base := v1.TaskGroups[0]
		v1.TaskGroups = nil
		for i := range 4 {
			tg := base.Copy()
			tg.Name = fmt.Sprintf("g%d", i)
			tg.Count = rng.Intn(5)
			rvUpdate(1+rng.Intn(3), rng.Intn(3))(tg)
			v1.TaskGroups = append(v1.TaskGroups, tg)
		}
		v2 := v1.Copy()
		v2.Version++
		v2.JobModifyIndex++
		var allocs []*structs.Allocation
		for _, tg := range v1.TaskGroups {
			job := v1
			if rng.Intn(3) == 0 {
				job = v2
			}
			for i := range rng.Intn(tg.Count + 1) {
				a := rvAlloc(job, i)
				a.TaskGroup, a.Name = tg.Name, structs.AllocName(job.ID, tg.Name, uint(i))
				if rng.Intn(5) == 0 {
					rvMigrating(a)
				}
				allocs = append(allocs, a)
			}
		}
		want := rvFingerprint(rvCase{job: v2, allocs: allocs}.run(t))
		for range 10 {
			shuffled := v2.Copy()
			rng.Shuffle(len(shuffled.TaskGroups), func(i, j int) {
				shuffled.TaskGroups[i], shuffled.TaskGroups[j] = shuffled.TaskGroups[j], shuffled.TaskGroups[i]
			})
			must.Eq(t, want, rvFingerprint(rvCase{job: shuffled, allocs: allocs}.run(t)), must.Sprintf("seed %d", seed))
		}
	}
}

// A rolling update of count allocations with max_parallel p, in which every
// updated allocation becomes healthy before the next evaluation, takes
// ceil(count / p) steps, updates at most p at a time, and then the deployment
// is successful.
func TestReconciler_Review_RollingUpdateSteps(t *testing.T) {
	ci.Parallel(t)
	for count := 1; count <= 12; count++ {
		for p := 1; p <= count+1; p++ {
			v1 := rvJob(count, rvUpdate(p, 0))
			v2 := rvNext(v1)
			allocs := rvAllocs(v1, count)
			var d *structs.Deployment
			steps := 0
			for {
				must.LessEq(t, count, steps, must.Sprintf("count %d max_parallel %d does not end", count, p))
				r := rvCase{job: v2, deployment: d, allocs: allocs}.run(t)
				if r.deployment != nil {
					d = r.deployment
				}
				if len(r.destructiveUpdate) == 0 {
					must.Len(t, 0, r.place)
					must.Len(t, 1, r.deploymentUpdates)
					must.Eq(t, structs.DeploymentStatusSuccessful, r.deploymentUpdates[0].Status)
					break
				}
				must.LessEq(t, p, len(r.destructiveUpdate))
				must.Len(t, 0, r.deploymentUpdates)
				steps++
				allocs = rvApply(v2, allocs, r)
				healthy := 0
				for _, a := range allocs {
					if a.Job.Version == v2.Version {
						rvInDeployment(d, pointer.Of(true), false)(a)
						healthy++
					}
				}
				d.TaskGroups["web"].HealthyAllocs = healthy
			}
			must.Eq(t, (count+p-1)/p, steps, must.Sprintf("count %d max_parallel %d", count, p))
		}
	}
}

// Properties of the name index for random used indexes: Next gives the asked
// number of names, below count and free as long as there are free ones;
// Highest gives used names, never more than asked, and none of the names it
// leaves is higher.
func TestAllocNameIndex_Review_Properties(t *testing.T) {
	ci.Parallel(t)
	for run := range int64(2000) {
		seed := rvPropertySeed + run
		rng := rand.New(rand.NewSource(seed))
		note := must.Sprintf("seed %d", seed)
		count := 1 + rng.Intn(20)
		job := rvJob(count)
		used := map[int]bool{}
		set := make(allocSet)
		for range rng.Intn(20) {
			a := rvAlloc(job, rng.Intn(2*count))
			used[int(a.Index())] = true
			set[a.ID] = a
		}
		free := 0
		for i := range count {
			if !used[i] {
				free++
			}
		}
		if free > 0 {
			n := 1 + rng.Intn(free)
			seen := map[int]bool{}
			for _, name := range newAllocNameIndex(job.ID, "web", count, set).Next(uint(n)) {
				i := int(allocNameToIndex(name))
				must.False(t, used[i] || seen[i], note)
				must.Less(t, count, i, note)
				seen[i] = true
			}
			must.MapLen(t, n, seen, note)
		}
		n := rng.Intn(len(used) + 2)
		highest := newAllocNameIndex(job.ID, "web", count, set).Highest(uint(n))
		must.MapLen(t, min(n, len(used)), highest, note)
		lowestTaken := 2 * count
		for name := range highest {
			i := int(allocNameToIndex(name))
			must.True(t, used[i], note)
			lowestTaken = min(lowestTaken, i)
		}
		if n > 0 {
			for i := range used {
				_, taken := highest[structs.AllocName(job.ID, "web", uint(i))]
				must.True(t, taken || i < lowestTaken, note)
			}
		}
	}
}
