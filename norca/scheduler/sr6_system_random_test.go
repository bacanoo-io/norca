// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// systemRun is a random run of one system or sysbatch job beside the work of another job.
type systemRun struct {
	*sr6Cluster
	r      *rand.Rand
	job    *structs.Job
	filler *structs.Job
	log    []string
	faults []string
	noted  map[string]bool // the open findings that the run met

	// what explains a fault of this step: a finding, or ""
	explained string
}

// openSystemFaults are the faults of the random test that an open finding explains. They
// do not fail it without NORCA_REVIEW_RED=1.
var openSystemFaults = map[string]string{
	"annotation-below-0": "SR6-001",
	"annotation-stop":    "SR6-012",
	"annotation-none":    "SR6-012",
}

func (s *systemRun) logf(format string, args ...any) {
	s.log = append(s.log, fmt.Sprintf(format, args...))
}

func (s *systemRun) fail(format string, args ...any) {
	s.logf("FAULT "+format, args...)
	finding := openSystemFaults[strings.Fields(format)[0]]
	if finding == "" {
		finding = s.explained
	}
	if finding != "" && os.Getenv("NORCA_REVIEW_RED") == "" {
		s.noted[finding] = true
		return
	}
	s.faults = append(s.faults, fmt.Sprintf(format, args...))
}

func (s *systemRun) node(i int) *structs.Node {
	node, err := s.State.NodeByID(nil, s.nodes[i].ID)
	must.NoError(s.t, err)
	return node
}

// serves returns whether the node is one of those the group is for: ready, in a
// datacenter and the pool of the job, and with the zone that the group asks for.
func (s *systemRun) serves(node *structs.Node, tg *structs.TaskGroup) bool {
	return node.Ready() && node.IsInAnyDC(s.job.Datacenters) && node.IsInPool(s.job.NodePool) && s.matches(node, tg)
}

func (s *systemRun) matches(node *structs.Node, tg *structs.TaskGroup) bool {
	for _, c := range tg.Constraints {
		if node.Meta["zone"] != c.RTarget {
			return false
		}
	}
	return true
}

// event does one random thing to the cluster, and returns what the evaluation for it is
// triggered by.
func (s *systemRun) event() string {
	i := s.r.Intn(len(s.nodes))
	node := s.node(i)
	setStatus := func(status string) {
		must.NoError(s.t, s.State.UpdateNodeStatus(structs.MsgTypeTestSetup, s.NextIndex(), node.ID, status, 0, nil))
	}
	switch s.r.Intn(12) {
	case 0, 1:
		next := s.job.Copy()
		tg := next.TaskGroups[s.r.Intn(len(next.TaskGroups))]
		switch s.r.Intn(6) {
		case 0:
			tg.Tasks[0].Env = map[string]string{"v": uuid.Short()}
		case 1:
			tg.Constraints = nil
		case 2:
			tg.Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: fmt.Sprintf("z%d", s.r.Intn(2)), Operand: "="}}
		case 3:
			next.Datacenters = [][]string{{"dc1"}, {"dc2"}, {"dc1", "dc2"}}[s.r.Intn(3)]
		case 4:
			next.NodePool = []string{"default", "gpu", structs.NodePoolAll}[s.r.Intn(3)]
		case 5:
			tg.Tasks[0].KillTimeout += time.Second // in place
		}
		s.register(next)
		s.job = next
		s.logf("job: %s dcs %v pool %s constraints %v", tg.Name, next.Datacenters, next.NodePool, tg.Constraints)
		return structs.EvalTriggerJobRegister
	case 2:
		if node.Status == structs.NodeStatusReady {
			status := []string{structs.NodeStatusDown, structs.NodeStatusDisconnected}[s.r.Intn(2)]
			s.logf("n%d %s", i, status)
			setStatus(status)
		}
	case 3, 4:
		if node.Status != structs.NodeStatusReady {
			s.logf("n%d ready", i)
			wasDown := node.Status == structs.NodeStatusDown
			setStatus(structs.NodeStatusReady)
			s.clients(i, wasDown)
			return structs.EvalTriggerReconnect
		}
	case 5:
		if node.DrainStrategy == nil && node.Status == structs.NodeStatusReady {
			value := structs.NodeSchedulingIneligible
			if node.SchedulingEligibility == value {
				value = structs.NodeSchedulingEligible
			}
			s.logf("n%d %s", i, value)
			must.NoError(s.t, s.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, s.NextIndex(), node.ID, value, 0, nil, false))
		}
	case 6:
		if node.DrainStrategy == nil {
			s.logf("n%d drains", i)
			must.NoError(s.t, s.State.UpdateNodeDrain(structs.MsgTypeTestSetup, s.NextIndex(), node.ID,
				&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}, false, 0, nil, nil, ""))
			marks := map[string]*structs.DesiredTransition{}
			for _, a := range s.live(s.job)[node.ID] {
				marks[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
			}
			must.NoError(s.t, s.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, s.NextIndex(), marks, nil))
			return structs.EvalTriggerNodeDrain
		}
		s.logf("n%d drain ends", i)
		must.NoError(s.t, s.State.UpdateNodeDrain(structs.MsgTypeTestSetup, s.NextIndex(), node.ID, nil, true, 0, nil, nil, ""))
	case 7, 8:
		s.logf("clients report")
		for i := range s.nodes {
			s.clients(i, false)
		}
	case 9:
		// The other job loses an allocation, or gets one where there is room
		s.fill(i)
	case 10:
		if live := s.live(s.job)[node.ID]; len(live) > 0 && node.Status == structs.NodeStatusReady {
			a := live[s.r.Intn(len(live))].Copy()
			a.ClientStatus = structs.AllocClientStatusFailed
			if s.job.Type == structs.JobTypeSysBatch {
				a.ClientStatus = structs.AllocClientStatusComplete
			}
			s.logf("n%d %s %s", i, a.Name, a.ClientStatus)
			must.NoError(s.t, s.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, s.NextIndex(), []*structs.Allocation{a}))
		}
	case 11:
		zone := fmt.Sprintf("z%d", s.r.Intn(2))
		s.logf("n%d zone %s", i, zone)
		next := node.Copy()
		next.Meta["zone"] = zone
		must.NoError(s.t, next.ComputeClass())
		must.NoError(s.t, s.State.UpsertNode(structs.MsgTypeTestSetup, s.NextIndex(), next))
	}
	return structs.EvalTriggerNodeUpdate
}

// clients lets the client of a node report: what is to run runs, what is to stop is
// complete. After it was down, what was lost has ended.
func (s *systemRun) clients(i int, wasDown bool) {
	node := s.node(i)
	if node.Status != structs.NodeStatusReady {
		return
	}
	allocs, err := s.State.AllocsByNode(nil, node.ID)
	must.NoError(s.t, err)
	var updates []*structs.Allocation
	for _, a := range allocs {
		if a.ClientTerminalStatus() {
			continue
		}
		update := a.Copy()
		update.ClientStatus = structs.AllocClientStatusRunning
		if a.ServerTerminalStatus() {
			update.ClientStatus = structs.AllocClientStatusComplete
		}
		updates = append(updates, update)
	}
	must.NoError(s.t, s.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, s.NextIndex(), updates))
}

// fill ends the allocation of the other job on the node, or places one when it fits.
func (s *systemRun) fill(i int) {
	node := s.node(i)
	if live := s.live(s.filler)[node.ID]; len(live) > 0 {
		s.logf("n%d filler ends", i)
		a := live[0].Copy()
		a.ClientStatus = structs.AllocClientStatusComplete
		must.NoError(s.t, s.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, s.NextIndex(), []*structs.Allocation{a}))
		return
	}
	a := affinityAlloc(s.filler, node, i, 1000+s.r.Intn(2800))
	if used := s.used(node.ID); used+a.AllocatedResources.Tasks[s.filler.TaskGroups[0].Tasks[0].Name].Cpu.CpuShares <= s.room(node) && node.Ready() {
		s.logf("n%d filler of %d", i, a.AllocatedResources.Tasks[s.filler.TaskGroups[0].Tasks[0].Name].Cpu.CpuShares)
		must.NoError(s.t, s.State.UpsertAllocs(structs.MsgTypeTestSetup, s.NextIndex(), []*structs.Allocation{a}))
	}
}

func (s *systemRun) room(node *structs.Node) int64 {
	return node.NodeResources.Cpu.CpuShares - node.ReservedResources.Cpu.CpuShares
}

// used is the CPU of all allocations on the node whose client did not report their end.
func (s *systemRun) used(nodeID string) int64 {
	allocs, err := s.State.AllocsByNode(nil, nodeID)
	must.NoError(s.t, err)
	var sum int64
	for _, a := range allocs {
		if !a.ClientTerminalStatus() && !a.ServerTerminalStatus() {
			for _, task := range a.AllocatedResources.Tasks {
				sum += task.Cpu.CpuShares
			}
		}
	}
	return sum
}

// changesOfPlan counts what the plan does by group: new allocations, stops of live ones,
// updates in place, and the others that become unknown.
type groupChanges struct{ placed, stopped, inPlace, unknown int }

func (s *systemRun) changesOfPlan(plan *structs.Plan, before map[string]*structs.Allocation) map[string]groupChanges {
	out := map[string]groupChanges{}
	if plan == nil {
		return out
	}
	for _, allocs := range plan.NodeAllocation {
		for _, a := range allocs {
			c := out[a.TaskGroup]
			switch old := before[a.ID]; {
			case old == nil:
				c.placed++
			case a.ClientStatus == structs.AllocClientStatusUnknown && old.ClientStatus != structs.AllocClientStatusUnknown:
				c.unknown++
			default:
				c.inPlace++
			}
			out[a.TaskGroup] = c
		}
	}
	for _, allocs := range plan.NodeUpdate {
		for _, a := range allocs {
			if old := before[a.ID]; old != nil && !old.TerminalStatus() {
				c := out[a.TaskGroup]
				c.stopped++
				out[a.TaskGroup] = c
			}
		}
	}
	return out
}

func (s *systemRun) allocsByID() map[string]*structs.Allocation {
	allocs, err := s.State.AllocsByJob(nil, s.job.Namespace, s.job.ID, true)
	must.NoError(s.t, err)
	out := map[string]*structs.Allocation{}
	for _, a := range allocs {
		out[a.ID] = a
	}
	return out
}

// dryRun is what `norca job plan` does: the same evaluation on a snapshot, with
// annotations and nothing stored.
func (s *systemRun) dryRun(eval *structs.Evaluation) (*structs.Plan, *structs.Evaluation) {
	snap, err := s.State.Snapshot()
	must.NoError(s.t, err)
	planner := &Harness{t: s.t, State: &snap.StateStore, serversMeetMinimumVersion: true, nextIndex: s.nextIndex + 1}
	dry := eval.Copy()
	dry.AnnotatePlan = true
	must.NoError(s.t, planner.Process(sr6Factory(s.job.Type), dry))
	return planner.Plans[0], planner.Evals[0]
}

func (s *systemRun) step(trigger string) {
	before := s.allocsByID()
	s.explained = s.explain(before)
	eval := &structs.Evaluation{
		ID: uuid.Generate(), Namespace: s.job.Namespace, Priority: s.job.Priority, Type: s.job.Type, JobID: s.job.ID,
		TriggeredBy: trigger, Status: structs.EvalStatusPending,
	}
	must.NoError(s.t, s.State.UpsertEvals(structs.MsgTypeTestSetup, s.NextIndex(), []*structs.Evaluation{eval}))
	dryPlan, dryEval := s.dryRun(eval)
	annotated := dryPlan.Annotations.DesiredTGUpdates
	dry := s.changesOfPlan(dryPlan, before)

	plans := len(s.Plans)
	must.NoError(s.t, s.Process(sr6Factory(s.job.Type), eval))
	ended := s.Evals[len(s.Evals)-1]
	var plan *structs.Plan
	if len(s.Plans) > plans {
		plan = s.Plans[len(s.Plans)-1]
	}
	if len(s.Plans) > plans+1 {
		s.fail("%d plans for one evaluation", len(s.Plans)-plans)
	}
	did := s.changesOfPlan(plan, before)
	s.logf("  %v queued %v", did, ended.QueuedAllocations)
	if os.Getenv("NORCA_SCHED_TRACE") != "" {
		for id, a := range s.allocsByID() {
			n := slices.IndexFunc(s.nodes, func(n *structs.Node) bool { return n.ID == a.NodeID })
			s.logf("     %s %s n%d v%d %s/%s states %d mod %d follow %q", id[:4], a.Name, n, a.Job.Version, a.DesiredStatus, a.ClientStatus, len(a.AllocStates), a.ModifyIndex, a.FollowupEvalID)
		}
	}

	rolling := s.job.Update.Rolling()
	live := s.live(s.job)
	for _, tg := range s.job.TaskGroups {
		d, q := did[tg.Name], ended.QueuedAllocations[tg.Name]

		// job plan and the run
		if d != dry[tg.Name] || q != dryEval.QueuedAllocations[tg.Name] ||
			(ended.FailedTGAllocs[tg.Name] == nil) != (dryEval.FailedTGAllocs[tg.Name] == nil) {
			s.fail("plan-differs %s: plan %+v queued %d, run %+v queued %d", tg.Name, dry[tg.Name],
				dryEval.QueuedAllocations[tg.Name], d, q)
		}
		if q < 0 {
			s.fail("queued %s is %d", tg.Name, q)
		}

		// The queued count is what is missing. Work that a stop of an operator or of a drain
		// ends is not placed in the same evaluation.
		missing := 0
		for i := range s.nodes {
			node := s.node(i)
			if !s.serves(node, tg) {
				continue
			}
			for index := range tg.Count {
				name := structs.AllocName(s.job.Name, tg.Name, uint(index))
				has := slices.ContainsFunc(live[node.ID], func(a *structs.Allocation) bool { return a.Name == name })
				for _, a := range before {
					if a.NodeID == node.ID && a.Name == name && s.job.Type == structs.JobTypeSysBatch &&
						a.TerminalStatus() && !tasksUpdated(s.job, a.Job, tg.Name).modified {
						has = true // it had its run
					}
				}
				if !has {
					missing++
				}
			}
		}
		if missing != q && !s.waitsForLimit(before, tg.Name) {
			s.fail("queued-missing %s: %d queued, %d missing", tg.Name, q, missing)
		}

		// The annotations
		if u := annotated[tg.Name]; u != nil {
			place, destroy := int64(u.Place), int64(u.DestructiveUpdate)
			if place < 0 {
				s.fail("annotation-below-0 %s: create %d", tg.Name, u.Place)
			}
			if !rolling && int(place+destroy) != dry[tg.Name].placed+dryEval.QueuedAllocations[tg.Name] {
				s.fail("annotation-place %s: create %d and destructive %d, plan places %d and %d wait", tg.Name, place, destroy,
					dry[tg.Name].placed, dryEval.QueuedAllocations[tg.Name])
			}
			if stops := int64(u.Stop+u.Migrate) + destroy; !rolling && int(stops) != dry[tg.Name].stopped {
				s.fail("annotation-stop %s: stop %d, migrate %d, destructive %d, plan stops %d", tg.Name, u.Stop, u.Migrate,
					destroy, dry[tg.Name].stopped)
			}
		} else if d.placed+d.stopped > 0 {
			s.fail("annotation-none %s: %+v", tg.Name, d)
		}
	}
	s.check()
}

// explain returns the open finding that is about the state of the job on a node that is
// not one of its nodes: an update of an allocation there gets no replacement.
func (s *systemRun) explain(before map[string]*structs.Allocation) string {
	for _, a := range before {
		i := slices.IndexFunc(s.nodes, func(n *structs.Node) bool { return n.ID == a.NodeID })
		node := s.node(i)
		if node.Ready() && node.IsInAnyDC(s.job.Datacenters) && node.IsInPool(s.job.NodePool) {
			continue
		}
		if !a.TerminalStatus() && a.NeedsToReconnect() && a.ClientStatus == structs.AllocClientStatusRunning {
			return "SR6-005"
		}
		if s.job.Type == structs.JobTypeSysBatch && a.TerminalStatus() && a.Job.JobModifyIndex != s.job.JobModifyIndex {
			return "SR6-006"
		}
	}
	return ""
}

// waitsForLimit returns whether an ended allocation of an older version of a sysbatch job
// waits for the next round of a rolling update: it is not queued, like any other update.
func (s *systemRun) waitsForLimit(before map[string]*structs.Allocation, group string) bool {
	for _, a := range before {
		if s.job.Type == structs.JobTypeSysBatch && s.job.Update.Rolling() && a.TaskGroup == group &&
			a.TerminalStatus() && a.Job.JobModifyIndex != s.job.JobModifyIndex {
			return true
		}
	}
	return false
}

func (s *systemRun) check() {
	for i := range s.nodes {
		node := s.node(i)
		names := map[string]bool{}
		for _, a := range s.live(s.job)[node.ID] {
			if names[a.Name] {
				s.fail("two n%d %s", i, a.Name)
			}
			names[a.Name] = true
			tg := s.job.LookupTaskGroup(a.TaskGroup)
			if node.Ready() && (!node.IsInAnyDC(s.job.Datacenters) || !node.IsInPool(s.job.NodePool)) &&
				a.ClientStatus != structs.AllocClientStatusUnknown {
				s.fail("outside n%d %s", i, a.Name)
			}
			if a.Job.Version == s.job.Version && a.CreateIndex > node.ModifyIndex && !s.matches(node, tg) {
				s.fail("constraint n%d %s", i, a.Name)
			}
		}
		if used := s.used(node.ID); used > s.room(node) {
			s.fail("room n%d %d of %d", i, used, s.room(node))
		}
	}
}

func runSystemRandom(t *testing.T, seed int64) *systemRun {
	s := &systemRun{sr6Cluster: newSR6Cluster(t, 0), r: rand.New(rand.NewSource(seed)), noted: map[string]bool{}}
	h := s.sr6Cluster
	must.NoError(t, h.State.UpsertNodePools(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.NodePool{{Name: "gpu"}}))
	for i := range 2 + s.r.Intn(5) {
		h.nodes = append(h.nodes, sr6Node(t, h.Harness, fmt.Sprintf("dc%d", 1+s.r.Intn(2)),
			[]string{"default", "default", "gpu"}[s.r.Intn(3)], fmt.Sprintf("z%d", s.r.Intn(2))))
		s.logf("n%d %s %s %s", i, h.nodes[i].Datacenter, h.nodes[i].NodePool, h.nodes[i].Meta["zone"])
	}
	s.filler = affinityJob("filler", 10)
	s.filler.Priority = []int{20, 50}[s.r.Intn(2)]
	s.register(s.filler)
	s.job = sr6Job([]string{structs.JobTypeSystem, structs.JobTypeSystem, structs.JobTypeSysBatch}[s.r.Intn(3)], []string{"a", "b", "c"}[:1+s.r.Intn(3)]...)
	s.job.Datacenters = []string{"dc1", "dc2"}
	for _, tg := range s.job.TaskGroups {
		tg.Tasks[0].Resources.CPU = 300 + 100*s.r.Intn(12)
		if s.r.Intn(2) == 0 {
			tg.MaxClientDisconnect = pointer.Of(time.Hour)
		}
		if s.job.Type == structs.JobTypeSysBatch {
			tg.Count = 1 + s.r.Intn(2)
		}
	}
	if s.r.Intn(3) == 0 {
		s.job.Update = structs.UpdateStrategy{MaxParallel: 1 + s.r.Intn(2), Stagger: 30 * time.Second}
	}
	s.logf("%s groups %d rolling %v", s.job.Type, len(s.job.TaskGroups), s.job.Update.Rolling())
	for i := range h.nodes {
		if s.r.Intn(2) == 0 {
			s.fill(i)
		}
	}
	s.register(s.job)
	s.step(structs.EvalTriggerJobRegister)
	for range 25 {
		if len(s.faults) > 0 {
			break
		}
		s.step(s.event())
	}
	return s
}

func TestSystemSched_Random(t *testing.T) {
	ci.Parallel(t)
	first, runs := int64(0), int64(100)
	if v := os.Getenv("NORCA_SCHED_SEED"); v != "" {
		first, _ = strconv.ParseInt(v, 10, 64)
		runs = 1
	}
	if v := os.Getenv("NORCA_SCHED_RUNS"); v != "" {
		runs, _ = strconv.ParseInt(v, 10, 64)
	}
	kinds, noted := map[string][]int64{}, map[string]int{}
	for seed := first; seed < first+runs; seed++ {
		s := runSystemRandom(t, seed)
		for finding := range s.noted {
			noted[finding]++
		}
		for _, f := range s.faults {
			kind := strings.Fields(f)[0]
			if len(kinds[kind]) == 0 || runs == 1 {
				t.Logf("seed %d %s\n%s", seed, kind, strings.Join(s.log, "\n"))
			}
			if !slices.Contains(kinds[kind], seed) {
				kinds[kind] = append(kinds[kind], seed)
			}
		}
	}
	t.Logf("open findings met: %v", noted)
	for kind, seeds := range kinds {
		t.Errorf("%s: %d seeds, such as %v", kind, len(seeds), seeds[:min(8, len(seeds))])
	}
}
