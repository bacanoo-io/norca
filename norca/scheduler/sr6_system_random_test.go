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
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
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

	// replaced has the times when a live allocation was stopped for a new version, by group
	replaced map[string][]replacedAlloc
	resumed  int // evaluations that were due by themselves, after a wait

	// extra decides on a quota of the namespace, and on rules of the job against its own
	// allocations of the zone. It draws apart, so that a run without them is not another one.
	extra *rand.Rand
	quota int64 // CPU, 0 for none
}

type replacedAlloc struct {
	id string
	at time.Time
}

// openSystemFaults are the faults of the random test that an open finding explains. They
// do not fail it without NORCA_REVIEW_RED=1.
var openSystemFaults = map[string]string{}

func (s *systemRun) logf(format string, args ...any) {
	s.log = append(s.log, fmt.Sprintf(format, args...))
}

func (s *systemRun) fail(format string, args ...any) {
	s.logf("FAULT "+format, args...)
	finding := openSystemFaults[strings.Fields(format)[0]]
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
	switch event := s.r.Intn(18); event {
	case 12, 13, 14, 15:
		d := time.Duration(1+s.r.Intn(45)) * time.Second
		if s.r.Intn(12) == 0 {
			d = 2 * time.Hour // past max_client_disconnect
		}
		s.pass(d)
	case 16:
		if live := s.live(s.job)[s.nodes[i].ID]; len(live) > 0 {
			a := live[s.r.Intn(len(live))]
			s.logf("n%d stop %s", i, a.Name)
			must.NoError(s.t, s.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, s.NextIndex(),
				map[string]*structs.DesiredTransition{a.ID: {Migrate: pointer.Of(true)}}, nil))
			return structs.EvalTriggerAllocStop
		}
	case 17:
		if len(s.nodes) < 8 {
			s.addNode()
		}
	default:
		return s.clusterEvent(i, event, 8)
	}
	return structs.EvalTriggerNodeUpdate
}

// clusterEvent does one of 12 things to the node or the job. In none of them time passes,
// so a run without a bubble of synctest can use it. The first 6 changes of the job are for
// all types of jobs.
func (s *systemRun) clusterEvent(i, event, changes int) string {
	node := s.node(i)
	setStatus := func(status string) {
		must.NoError(s.t, s.State.UpdateNodeStatus(structs.MsgTypeTestSetup, s.NextIndex(), node.ID, status, 0, nil))
	}
	switch event {
	case 0, 1:
		next := s.job.Copy()
		tg := next.TaskGroups[s.r.Intn(len(next.TaskGroups))]
		switch s.r.Intn(changes) {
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
		case 6:
			tg.Tasks[0].Resources.CPU = 300 + 100*s.r.Intn(20)
		case 7:
			s.setUpdate(next)
		}
		if s.extra != nil && s.extra.Intn(5) == 0 {
			s.logf("rule of %s against the job: %t", tg.Name, tg.Separate == nil)
			if tg.Separate == nil {
				tg.Separate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "random"}, Scope: "${meta.zone}", Required: true}}
			} else {
				tg.Separate = nil
			}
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
		if a.ClientTerminalStatus() || a.JobID != s.job.ID {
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

// process is Harness.Process without the goroutine that it leaves, for a bubble of synctest.
func (s *systemRun) process(h *Harness, eval *structs.Evaluation) {
	events := make(chan any, 100)
	before, plans := h.Snapshot(), len(h.Plans)
	h.setGuard()
	must.NoError(s.t, sr6Factory(s.job.Type)(testlog.HCLogger(s.t), events, h.Snapshot(), h).Process(eval))
	h.checkGuard()
	close(events)
	for _, plan := range h.Plans[min(plans, len(h.Plans)):] {
		refused, err := NewAllocAffinityChecker(before, testlog.HCLogger(s.t)).Violations(plan)
		must.NoError(s.t, err)
		if len(refused) > 0 {
			s.fail("rule-broken: %v", refused)
		}
	}
	for event := range events {
		if collision, ok := event.(*PortCollisionEvent); ok {
			s.fail("port-collision %s", collision.Reason)
		}
	}
}

// dryRun is what `norca job plan` does: the same evaluation on a snapshot, with
// annotations and nothing stored.
func (s *systemRun) dryRun(eval *structs.Evaluation) (*structs.Plan, *structs.Evaluation) {
	snap, err := s.State.Snapshot()
	must.NoError(s.t, err)
	planner := &Harness{t: s.t, State: &snap.StateStore, serversMeetMinimumVersion: true, nextIndex: s.nextIndex + 1}
	dry := eval.Copy()
	dry.AnnotatePlan = true
	s.process(planner, dry)
	return planner.Plans[0], planner.Evals[0]
}

// addNode adds a node with a random datacenter, pool and zone.
func (s *systemRun) addNode() {
	i := len(s.nodes)
	s.nodes = append(s.nodes, sr6Node(s.t, s.Harness, fmt.Sprintf("dc%d", 1+s.r.Intn(2)),
		[]string{"default", "default", "gpu"}[s.r.Intn(3)], fmt.Sprintf("z%d", s.r.Intn(2))))
	s.logf("n%d %s %s %s", i, s.nodes[i].Datacenter, s.nodes[i].NodePool, s.nodes[i].Meta["zone"])
}

// setUpdate gives the job or its groups random update blocks.
func (s *systemRun) setUpdate(job *structs.Job) {
	block := func() structs.UpdateStrategy {
		if s.r.Intn(3) == 0 {
			return structs.UpdateStrategy{}
		}
		return structs.UpdateStrategy{MaxParallel: 1 + s.r.Intn(2), Stagger: time.Duration(10*(1+s.r.Intn(4))) * time.Second}
	}
	job.Update = block()
	for _, tg := range job.TaskGroups {
		tg.Update = nil
		if job.Type == structs.JobTypeSystem && s.r.Intn(2) == 0 {
			tg.Update = pointer.Of(block())
		}
		s.logf("update of %s: %+v", tg.Name, *systemUpdateStrategy(job, tg))
	}
}

func (s *systemRun) pending() (evals []*structs.Evaluation) {
	all, err := s.State.EvalsByJob(nil, s.job.Namespace, s.job.ID)
	must.NoError(s.t, err)
	for _, eval := range all {
		if eval.Status == structs.EvalStatusPending {
			evals = append(evals, eval)
		}
	}
	slices.SortFunc(evals, func(a, b *structs.Evaluation) int { return int(a.CreateIndex) - int(b.CreateIndex) })
	return evals
}

func evalDue(eval *structs.Evaluation) time.Time {
	if !eval.WaitUntil.IsZero() {
		return eval.WaitUntil
	}
	return time.Unix(0, eval.CreateTime).Add(eval.Wait)
}

// pass lets time go by, and processes the evaluations that get due.
func (s *systemRun) pass(d time.Duration) {
	s.logf("%s pass", d)
	for end := time.Now().Add(d); len(s.faults) == 0; {
		pending := s.pending()
		if len(pending) == 0 {
			time.Sleep(time.Until(end))
			return
		}
		next := slices.MinFunc(pending, func(a, b *structs.Evaluation) int { return evalDue(a).Compare(evalDue(b)) })
		if evalDue(next).After(end) {
			time.Sleep(time.Until(end))
			return
		}
		time.Sleep(time.Until(evalDue(next)))
		s.logf("%s is due", next.TriggeredBy)
		s.resumed++
		s.evaluate(next)
	}
}

func (s *systemRun) step(trigger string) {
	eval := &structs.Evaluation{
		ID: uuid.Generate(), Namespace: s.job.Namespace, Priority: s.job.Priority, Type: s.job.Type, JobID: s.job.ID,
		TriggeredBy: trigger, Status: structs.EvalStatusPending, CreateTime: time.Now().UnixNano(),
	}
	must.NoError(s.t, s.State.UpsertEvals(structs.MsgTypeTestSetup, s.NextIndex(), []*structs.Evaluation{eval}))
	s.evaluate(eval)
}

// store writes what an evaluation left, as the servers do: one blocked evaluation is kept
// for the job.
func (s *systemRun) store(ended *structs.Evaluation, created []*structs.Evaluation) {
	all, err := s.State.EvalsByJob(nil, s.job.Namespace, s.job.ID)
	must.NoError(s.t, err)
	write := slices.Clone(created)
	if slices.ContainsFunc(created, func(e *structs.Evaluation) bool { return e.Status == structs.EvalStatusBlocked }) {
		for _, eval := range all {
			if eval.Status == structs.EvalStatusBlocked {
				eval = eval.Copy()
				eval.Status = structs.EvalStatusCancelled
				write = append(write, eval)
			}
		}
	}
	must.NoError(s.t, s.State.UpsertEvals(structs.MsgTypeTestSetup, s.NextIndex(), write))
	must.NoError(s.t, s.State.UpsertEvals(structs.MsgTypeTestSetup, s.NextIndex(), []*structs.Evaluation{ended.Copy()}))
}

func (s *systemRun) evaluate(eval *structs.Evaluation) {
	before := s.allocsByID()
	stored, err := s.State.JobByID(nil, s.job.Namespace, s.job.ID)
	must.NoError(s.t, err)
	finished := stored.Finished()
	dryPlan, dryEval := s.dryRun(eval)
	annotated := dryPlan.Annotations.DesiredTGUpdates
	dry := s.changesOfPlan(dryPlan, before)

	plans, created := len(s.Plans), len(s.CreateEvals)
	s.process(s.Harness, eval)
	ended := s.Evals[len(s.Evals)-1]
	s.store(ended, s.CreateEvals[created:])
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
		for group, metric := range ended.FailedTGAllocs {
			s.logf("     %s refused: %v %v %v", group, metric.ConstraintFiltered, metric.DimensionExhausted, metric.QuotaExhausted)
		}
		for id, a := range s.allocsByID() {
			n := slices.IndexFunc(s.nodes, func(n *structs.Node) bool { return n.ID == a.NodeID })
			s.logf("     %s %s n%d cpu %d v%d %s/%s states %d mod %d follow %q", id[:4], a.Name, n, a.AllocatedResources.Tasks["web"].Cpu.CpuShares, a.Job.Version, a.DesiredStatus, a.ClientStatus, len(a.AllocStates), a.ModifyIndex, a.FollowupEvalID)
		}
	}

	s.checkRounds(before)
	live := s.live(s.job)
	for _, tg := range s.job.TaskGroups {
		rolling := systemUpdateStrategy(s.job, tg).Rolling()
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

		// The queued count is what is missing, and what keeps an older version for want of room.
		// What waits for the next round of a rolling update is not queued.
		missing, outdated := 0, 0
		for i := range s.nodes {
			node := s.node(i)
			if !s.serves(node, tg) {
				continue
			}
			for index := range tg.Count {
				switch s.state(node.ID, tg.Name, index, live[node.ID]) {
				case "missing":
					missing++
				case "outdated":
					outdated++
				}
			}
		}
		if finished {
			// A sysbatch job that has ended does not start again
			if d.placed+d.stopped+d.inPlace+q > 0 || len(ended.FailedTGAllocs) > 0 {
				s.fail("finished %s: %+v, %d queued", tg.Name, d, q)
			}
			continue
		}
		if q < missing || q > missing+outdated || !rolling && q != missing+outdated {
			s.fail("queued-missing %s: %d queued, %d missing, %d outdated", tg.Name, q, missing, outdated)
		}

		// The annotations
		if u := annotated[tg.Name]; u != nil {
			place, destroy := int64(u.Place), int64(u.DestructiveUpdate)
			if place < 0 {
				s.fail("annotation-below-0 %s: create %d", tg.Name, u.Place)
			}
			if int(place+destroy) != dry[tg.Name].placed+dryEval.QueuedAllocations[tg.Name] {
				s.fail("annotation-place %s: create %d and destructive %d, plan places %d and %d wait", tg.Name, place, destroy,
					dry[tg.Name].placed, dryEval.QueuedAllocations[tg.Name])
			}
			if stops := int64(u.Stop+u.Migrate) + destroy; int(stops) < dry[tg.Name].stopped || int(stops) > dry[tg.Name].stopped+q-missing {
				s.fail("annotation-stop %s: stop %d, migrate %d, destructive %d, plan stops %d", tg.Name, u.Stop, u.Migrate,
					destroy, dry[tg.Name].stopped)
			}
			if !rolling {
				exact := dry[tg.Name].stopped
				back := 0
				for i := range s.nodes {
					node := s.node(i)
					for _, l := range live[node.ID] {
						if l.TaskGroup != tg.Name || !s.serves(node, tg) || l.ServerTerminalStatus() {
							continue
						}
						index := -1
						for i := range tg.Count {
							if l.GroupIndex() == fmt.Sprintf("%s[%d]", tg.Name, i) {
								index = i
							}
						}
						if index < 0 || before[l.ID] == nil || s.state(node.ID, tg.Name, index, live[node.ID]) != "outdated" {
							continue
						}
						if b := before[l.ID]; b != nil && b.DesiredTransition.ShouldMigrate() {
							continue // stopped before: a create
						}
						exact++
						if b := before[l.ID]; b != nil && b.ClientStatus == structs.AllocClientStatusUnknown || b != nil && b.NeedsToReconnect() {
							back++
						}
					}
				}
				if got := int(u.Stop + u.Migrate + u.DestructiveUpdate); got != exact {
					for _, b := range before {
						if l := s.allocsByID()[b.ID]; b.TaskGroup == tg.Name {
							s.logf("   %s on %s before %s/%s after %s/%s %q migrate %v", b.ID[:4], b.Name, b.DesiredStatus, b.ClientStatus, l.DesiredStatus, l.ClientStatus, l.DesiredDescription, b.DesiredTransition.ShouldMigrate())
						}
					}
					s.fail("exact-stop %s: %+v, plan %+v, want %d", tg.Name, *u, dry[tg.Name], exact)
				}
				if got := int(u.InPlaceUpdate); got+back != dry[tg.Name].inPlace && got != dry[tg.Name].inPlace {
					s.fail("exact-in-place %s: %+v, plan %+v, back %d", tg.Name, *u, dry[tg.Name], back)
				}
			}
			if held := dry[tg.Name].inPlace - int(u.InPlaceUpdate); held < 0 || held > int(u.Ignore)+int(u.DestructiveUpdate) {
				s.fail("annotation-in-place %s: %d, plan %d", tg.Name, u.InPlaceUpdate, dry[tg.Name].inPlace)
			}
		} else if d.placed+d.stopped > 0 {
			s.fail("annotation-none %s: %+v", tg.Name, d)
		}
	}
	s.check()
}

// checkRounds checks what an evaluation did for the rolling updates of the groups.
func (s *systemRun) checkRounds(before map[string]*structs.Allocation) {
	now := time.Now()
	after := s.allocsByID()
	round := map[string][]string{}
	for id, old := range before {
		if a := after[id]; old.TerminalStatus() || a.DesiredStatus != structs.AllocDesiredStatusStop || a.DesiredDescription != allocUpdating {
			continue
		}
		round[old.TaskGroup] = append(round[old.TaskGroup], id)

		// What is stopped for a new version has it in the same plan, or only others of
		// older versions are in its way
		node, tg := s.State, s.job.LookupTaskGroup(old.TaskGroup)
		n, err := node.NodeByID(nil, old.NodeID)
		must.NoError(s.t, err)
		if s.serves(n, tg) && !slices.ContainsFunc(s.live(s.job)[old.NodeID], func(a *structs.Allocation) bool {
			return a.GroupIndex() == old.GroupIndex() && before[a.ID] == nil
		}) && !s.fitsWithoutOlder(before, after, false)[id] {
			s.fail("update-lost %s on %s", old.Name, old.NodeID[:4])
		}
	}
	for group, ids := range round {
		strategy := systemUpdateStrategy(s.job, s.job.LookupTaskGroup(group))
		if strategy.Rolling() {
			recent := 0
			for _, old := range s.replaced[group] {
				// One that got no new version and whose node went down then is lost,
				// and nothing tells any more that it was stopped for an update
				lost := after[old.id].NextAllocation == "" && after[old.id].ClientStatus == structs.AllocClientStatusLost
				if now.Sub(old.at) < strategy.Stagger && !lost {
					recent++
				}
			}
			if recent+len(ids) > strategy.MaxParallel {
				s.fail("round %s: %d updated after %d within %s, max_parallel %d", group, len(ids), recent, strategy.Stagger, strategy.MaxParallel)
			}
		}
		for _, id := range ids {
			s.replaced[group] = append(s.replaced[group], replacedAlloc{id, now})
		}
	}

	// A second one is made only when the next round comes earlier than the first one
	var last time.Time
	for _, eval := range s.pending() {
		if eval.TriggeredBy != structs.EvalTriggerRollingUpdate {
			continue
		}
		if due := evalDue(eval); !last.IsZero() && !due.Before(last) {
			s.fail("rounds-pending: two evaluations wait for the next round")
		} else {
			last = due
		}
	}
}

// fitsWithoutOlder returns the live allocations of older versions whose new one fits when all
// of these are gone. What the plan between before and after placed does not count, and a job
// that can be preempted only when strict.
func (s *systemRun) fitsWithoutOlder(before, after map[string]*structs.Allocation, strict bool) map[string]bool {
	cpu := func(a *structs.Allocation) (sum int64) {
		for _, task := range a.AllocatedResources.Tasks {
			sum += task.Cpu.CpuShares
		}
		return sum
	}
	goes := map[string]bool{}
	var all []*structs.Allocation
	for id, a := range before {
		if a.TerminalStatus() {
			continue
		}
		node, err := s.State.NodeByID(nil, a.NodeID)
		must.NoError(s.t, err)
		all = append(all, a)
		stopped := after[id].DesiredStatus == structs.AllocDesiredStatusStop
		tg := s.job.LookupTaskGroup(a.TaskGroup)
		goes[id] = stopped || node.Ready() && node.IsInAnyDC(s.job.Datacenters) && node.IsInPool(s.job.NodePool) &&
			a.ClientStatus != structs.AllocClientStatusUnknown &&
			a.Job.JobModifyIndex != s.job.JobModifyIndex && tasksUpdated(s.job, a.Job, tg.Name).modified
	}
	used := int64(0)
	for _, a := range all {
		used += cpu(a)
	}
	for _, allocs := range s.live(s.filler) {
		for _, a := range allocs {
			all = append(all, a)
			used += cpu(a)
		}
	}
	fits := func(old *structs.Allocation) bool {
		node, err := s.State.NodeByID(nil, old.NodeID)
		must.NoError(s.t, err)
		tg := s.job.LookupTaskGroup(old.TaskGroup)
		if !s.matches(node, tg) {
			return true // it is stopped without a new one
		}
		onNode, inQuota := int64(tg.Tasks[0].Resources.CPU), int64(tg.Tasks[0].Resources.CPU)
		for _, a := range all {
			filler := a.JobID == s.filler.ID
			if goes[a.ID] || filler && !strict && s.filler.Priority < s.job.Priority {
				continue
			}
			inQuota += cpu(a)
			if a.NodeID == node.ID {
				onNode += cpu(a)
			}
			other, err := s.State.NodeByID(nil, a.NodeID)
			must.NoError(s.t, err)
			if !filler && tg.Separate != nil && other.Meta["zone"] == node.Meta["zone"] {
				return false
			}
		}
		// Over a limit, an update may take what it gives up
		return onNode <= s.room(node) && (s.quota == 0 || inQuota <= max(s.quota, used))
	}
	for again := true; again; {
		again = false
		for _, a := range all {
			if goes[a.ID] && after[a.ID].DesiredStatus != structs.AllocDesiredStatusStop && !fits(a) {
				goes[a.ID], again = false, true
			}
		}
	}
	out := map[string]bool{}
	for _, a := range all {
		if goes[a.ID] {
			out[a.ID] = true
		}
	}
	return out
}

// settle gives the update of the job the time that it needs, on nodes that all work. Then
// nothing but room can be in the way of the present version.
func (s *systemRun) settle() {
	s.logf("settle")
	for i := range s.nodes {
		node := s.node(i)
		wasDown := node.Status == structs.NodeStatusDown
		must.NoError(s.t, s.State.UpdateNodeStatus(structs.MsgTypeTestSetup, s.NextIndex(), node.ID, structs.NodeStatusReady, 0, nil))
		must.NoError(s.t, s.State.UpdateNodeDrain(structs.MsgTypeTestSetup, s.NextIndex(), node.ID, nil, true, 0, nil, nil, ""))
		s.clients(i, wasDown)
	}
	s.step(structs.EvalTriggerNodeUpdate)
	s.pass(time.Hour)
	if len(s.faults) > 0 {
		return
	}
	// What an evaluation stopped makes room when its client reports the end, which wakes the
	// blocked one
	for range 20 {
		plans := len(s.Plans)
		for i := range s.nodes {
			s.clients(i, false)
		}
		s.step(structs.EvalTriggerQueuedAllocs)
		s.pass(time.Hour)
		if len(s.faults) > 0 {
			return
		}
		if len(s.Plans) == plans {
			break
		}
	}
	if waiting := s.pending(); len(waiting) > 0 {
		s.fail("update-endless: %d evaluations after an hour", len(waiting))
	}
	queued := s.Evals[len(s.Evals)-1].QueuedAllocations
	job, err := s.State.JobByID(nil, s.job.Namespace, s.job.ID)
	must.NoError(s.t, err)
	if job.Finished() {
		return
	}
	all := s.allocsByID()
	for id := range s.fitsWithoutOlder(all, all, true) {
		s.fail("update-stuck %s: only older ones are in the way", all[id].Name)
	}
	live := s.live(s.job)
	for _, tg := range s.job.TaskGroups {
		left := 0
		for i := range s.nodes {
			for index := range tg.Count {
				if node := s.node(i); s.serves(node, tg) && s.state(node.ID, tg.Name, index, live[node.ID]) != "" {
					left++
				}
			}
		}
		if left != queued[tg.Name] {
			s.fail("update-ended %s: %d left, %d queued", tg.Name, left, queued[tg.Name])
		}
	}
	if s.job.Type == structs.JobTypeSysBatch && len(s.faults) == 0 {
		s.end(queued)
	}
}

// end lets all that runs of a sysbatch job end. The job is finished then, unless an
// allocation waits for room, or no allocation of its version ever had a node.
func (s *systemRun) end(queued map[string]int) {
	var updates []*structs.Allocation
	finished := false
	for _, a := range s.allocsByID() {
		finished = finished || a.Job.JobModifyIndex == s.job.JobModifyIndex
		if !a.TerminalStatus() {
			a = a.Copy()
			a.ClientStatus = structs.AllocClientStatusComplete
			updates = append(updates, a)
		}
	}
	for _, waiting := range queued {
		finished = finished && waiting == 0
	}
	must.NoError(s.t, s.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, s.NextIndex(), updates))
	job, err := s.State.JobByID(nil, s.job.Namespace, s.job.ID)
	must.NoError(s.t, err)
	if job.Finished() != finished {
		s.fail("sysbatch-end: status %s, finished %t, queued %v", job.Status, finished, queued)
	}
}

// state returns what the job has on a node for an index of a group: "" for an allocation of
// the present version, or one that needs no new one, "outdated" for one of an older version,
// and "missing". An allocation of a sysbatch job that has ended had its run.
func (s *systemRun) state(nodeID, group string, index int, live []*structs.Allocation) string {
	groupIndex := fmt.Sprintf("%s[%d]", group, index)
	var last *structs.Allocation
	for _, a := range live {
		if a.GroupIndex() == groupIndex {
			last = a
		}
	}
	if last == nil && s.job.Type == structs.JobTypeSysBatch {
		for _, a := range s.allocsByID() {
			if a.NodeID == nodeID && a.GroupIndex() == groupIndex && (last == nil || last.CreateIndex < a.CreateIndex) {
				last = a
			}
		}
	}
	switch {
	case last == nil:
		return "missing"
	case !last.TerminalStatus() && last.ClientStatus == structs.AllocClientStatusUnknown:
		return "" // its client is away
	case last.Job.JobModifyIndex != s.job.JobModifyIndex && tasksUpdated(s.job, last.Job, group).modified:
		return "outdated"
	}
	return ""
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
	s := &systemRun{sr6Cluster: newSR6Cluster(t, 0), r: rand.New(rand.NewSource(seed)), noted: map[string]bool{},
		replaced: map[string][]replacedAlloc{}}
	h := s.sr6Cluster
	h.OptimizePlan(true) // as the servers store it, with the time of a stop
	must.NoError(t, h.State.UpsertNodePools(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.NodePool{{Name: "gpu"}}))
	for range 2 + s.r.Intn(5) {
		s.addNode()
	}
	s.filler = affinityJob("filler", 10)
	s.filler.Priority = []int{20, 50}[s.r.Intn(2)]
	s.register(s.filler)
	s.job = sr6Job([]string{structs.JobTypeSystem, structs.JobTypeSystem, structs.JobTypeSysBatch}[s.r.Intn(3)], []string{"a", "b", "c"}[:1+s.r.Intn(3)]...)
	s.job.Datacenters = []string{"dc1", "dc2"}
	s.job.Meta = map[string]string{"app": "random"}
	s.extra = rand.New(rand.NewSource(seed + 1<<32))
	if s.extra.Intn(4) == 0 {
		s.quota = int64(1000 * (2 + s.extra.Intn(8)))
		s.logf("quota %d", s.quota)
		ns := mock.Namespace()
		ns.Name, ns.Quota = structs.DefaultNamespace, "q"
		spec := &structs.QuotaSpec{Name: "q", Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: int(s.quota)}}}}
		must.NoError(t, s.State.UpsertQuotaSpecs(structs.MsgTypeTestSetup, s.NextIndex(), []*structs.QuotaSpec{spec}))
		must.NoError(t, s.State.UpsertNamespaces(s.NextIndex(), []*structs.Namespace{ns}))
	}
	for _, tg := range s.job.TaskGroups {
		tg.Tasks[0].Resources.CPU = 300 + 100*s.r.Intn(12)
		if s.r.Intn(2) == 0 {
			tg.MaxClientDisconnect = pointer.Of(time.Hour)
		}
		if s.job.Type == structs.JobTypeSysBatch {
			tg.Count = 1 + s.r.Intn(2)
		}
	}
	s.logf("%s groups %d", s.job.Type, len(s.job.TaskGroups))
	if s.r.Intn(2) == 0 {
		s.setUpdate(s.job)
	}
	for i := range h.nodes {
		if s.r.Intn(2) == 0 {
			s.fill(i)
		}
	}
	s.register(s.job)
	s.step(structs.EvalTriggerJobRegister)
	for range 30 {
		if len(s.faults) > 0 {
			return s
		}
		if trigger := s.event(); len(s.faults) == 0 {
			s.step(trigger)
		}
	}
	if len(s.faults) == 0 {
		s.settle()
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
	kinds, noted, resumed := map[string][]int64{}, map[string]int{}, 0
	for seed := first; seed < first+runs; seed++ {
		var s *systemRun
		synctest.Test(t, func(t *testing.T) { s = runSystemRandom(t, seed) })
		resumed += s.resumed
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
	t.Logf("open findings met: %v, evaluations after a wait: %d", noted, resumed)
	if runs >= 100 {
		must.Positive(t, resumed)
	}
	for kind, seeds := range kinds {
		t.Errorf("%s: %d seeds, such as %v", kind, len(seeds), seeds[:min(8, len(seeds))])
	}
}
