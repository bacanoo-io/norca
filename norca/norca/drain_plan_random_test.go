// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/drainplan"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// The drain plan of a node says for which work of the node the scheduler has no other
// place. Here random clusters with random jobs run, the plan of some nodes is asked, the
// nodes are drained, and what the schedulers then did is compared with the plan. They are
// measurements: NORCA_SCHED_FLEET is the number of clusters, and without it they are
// skipped.
//
//	NORCA_SCHED_FLEET=1500 go test ./norca/ -run TestDrainPlan_ -v

// drainWorld drains nodes of one random cluster.
type drainWorld struct {
	nodes  int  // how many nodes drain
	inTurn bool // the drain of a node is done before the next one is asked for
	force  bool // drain a node also when its plan names work without a place
	steps  bool // the allocations of a node move one at a time

	order   []string // the nodes to come, nil before the first drain
	began   time.Time
	drained int
	work    []*structs.Allocation // what ran on the drained nodes
	marks   []*structs.Allocation // of these the ones that still have to move
	stuck   map[string]string     // why work has no place, by group, as the plans say
	named   int                   // how many allocations the plans named
	before  map[string]int        // how many allocations of a group ran before its drain
	missing map[string]int        // how many fewer run at the end, nil when no node was drained
}

func groupOf(a *structs.Allocation) string { return a.Namespace + "/" + a.JobID + "/" + a.TaskGroup }

// pick takes the first nodes by name that have work of a service or batch job out of
// service.
func (w *drainWorld) pick(s *simtest.Sim) error {
	w.order = []string{}
	c := s.Cluster()
	hasWork := map[string]bool{}
	for _, a := range c.Allocs {
		if check.Live(a) && !a.TerminalStatus() && a.Job.Type != structs.JobTypeSystem && a.Job.Type != structs.JobTypeSysBatch {
			hasWork[a.NodeID] = true
		}
	}
	nodes := slices.DeleteFunc(slices.Collect(maps.Values(c.Nodes)), func(n *structs.Node) bool { return !n.Ready() || !hasWork[n.ID] })
	if len(nodes) < w.nodes {
		return nil
	}
	slices.SortFunc(nodes, func(a, b *structs.Node) int { return strings.Compare(a.Name, b.Name) })
	w.began, w.stuck, w.before = time.Now(), map[string]string{}, map[string]int{}
	for _, n := range nodes[:w.nodes] {
		w.order = append(w.order, n.ID)
		if w.nodes == 1 {
			break
		}
		if err := s.State.UpdateNodeEligibility(structs.NodeUpdateEligibilityRequestType, s.Next(), n.ID, structs.NodeSchedulingIneligible, time.Now().Unix(), nil, false); err != nil {
			return err
		}
	}
	return nil
}

// drain asks for the plans of the nodes and drains those whose work has a place: all nodes
// at once, or one at each call. The next plan sees that the node before it drains.
func (w *drainWorld) drain(s *simtest.Sim, _ simtest.Event) error {
	if w.order == nil {
		if err := w.pick(s); err != nil {
			return err
		}
	}
	now := w.order
	if w.inTurn {
		now = now[:min(1, len(now))]
	}
	w.order = w.order[len(now):]
	var gone []*structs.Allocation
	for _, id := range now {
		snap, err := s.State.Snapshot()
		if err != nil {
			return err
		}
		plan := drainplan.New(hclog.New(&hclog.LoggerOptions{Output: io.Discard}), snap)
		own, err := plan.Allocs(id)
		if err != nil {
			return err
		}
		stuck, _, err := plan.Check(id, own, drainplan.Limits{})
		if err != nil {
			return err
		}
		for _, x := range stuck {
			w.stuck[groupOf(x.Alloc)] = strings.TrimSpace(x.Kind + " " + x.Reason)
		}
		w.named += len(stuck)
		if len(stuck) > 0 && !w.force {
			continue
		}
		gone = append(gone, own...)
		w.drained++
		strategy := &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: -1}, StartedAt: time.Now()}
		if err := s.State.UpdateNodeDrain(structs.NodeUpdateDrainRequestType, s.Next(), id, strategy, false, time.Now().Unix(), nil, nil, ""); err != nil {
			return err
		}
	}
	for g, n := range runningOf(s, gone) {
		if _, isKnown := w.before[g]; !isKnown {
			w.before[g] = n
		}
	}
	w.work = append(w.work, gone...)
	if w.steps {
		w.marks = gone
		return nil
	}
	return w.move(s, gone)
}

// step moves the next allocation, as max_parallel of the migrate block does.
func (w *drainWorld) step(s *simtest.Sim, _ simtest.Event) error {
	if len(w.marks) == 0 {
		return nil
	}
	a := w.marks[0]
	w.marks = w.marks[1:]
	if now, _ := s.State.AllocByID(nil, a.ID); now == nil || now.TerminalStatus() {
		return nil
	}
	return w.move(s, []*structs.Allocation{a})
}

// move marks the allocations as the drainer does.
func (w *drainWorld) move(s *simtest.Sim, allocs []*structs.Allocation) error {
	if len(allocs) == 0 {
		return nil
	}
	marks, jobs := map[string]*structs.DesiredTransition{}, map[string]*structs.Job{}
	for _, a := range allocs {
		marks[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
		jobs[a.Namespace+"/"+a.JobID] = a.Job
	}
	if err := s.State.UpdateAllocsDesiredTransitions(structs.AllocUpdateDesiredTransitionRequestType, s.Next(), marks, nil); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(jobs)) {
		s.Enqueue(s.NewEval(jobs[k], structs.EvalTriggerNodeDrain))
	}
	return nil
}

// result counts the work that is missing, by group.
func (w *drainWorld) result(s *simtest.Sim, _ simtest.Event) error {
	if w.drained == 0 && w.named == 0 {
		return nil
	}
	w.missing = map[string]int{}
	after := runningOf(s, w.work)
	for g, n := range w.before {
		if left, isNeeded := after[g]; isNeeded && left < n {
			w.missing[g] = n - left
		}
	}
	return nil
}

// runningOf counts the running allocations of the groups of the work, up to the count of
// the group. A group that is gone or stopped is left out.
func runningOf(s *simtest.Sim, work []*structs.Allocation) map[string]int {
	out := map[string]int{}
	for _, a := range work {
		if _, isDone := out[groupOf(a)]; isDone {
			continue
		}
		job, _ := s.State.JobByID(nil, a.Namespace, a.JobID)
		if job == nil || job.Stopped() || job.LookupTaskGroup(a.TaskGroup) == nil {
			continue
		}
		allocs, _ := s.State.AllocsByJob(nil, a.Namespace, a.JobID, false)
		n := 0
		for _, b := range allocs {
			if b.TaskGroup == a.TaskGroup && !b.TerminalStatus() {
				n++
			}
		}
		out[groupOf(a)] = min(n, job.LookupTaskGroup(a.TaskGroup).Count)
	}
	return out
}

// drainScenario is a random cluster that comes to rest and in which nodes then drain. The
// result is the last event.
func drainScenario(seed uint64, preempt bool, w *drainWorld) (simtest.Config, simtest.Scenario) {
	cfg := simtest.DefaultConfig()
	cfg.Replays = 0
	cfg.Handlers = map[simtest.Kind]simtest.Handler{"plan-drain": w.drain, "plan-step": w.step, "plan-result": w.result}
	sc := simtest.Generate(seed, cfg)
	sc.Cluster.Preemption = preempt
	for i := range sc.Events {
		sc.Events[i].Hold = false
	}
	clients := simtest.Event{Kind: simtest.Clients, Share: 100}
	sc.Events = append(sc.Events, clients, simtest.Event{Kind: simtest.Pass, Wait: 10 * time.Minute}, clients)
	drains := 1
	if w.inTurn {
		drains = w.nodes
	}
	for range drains {
		sc.Events = append(sc.Events, clients, clients, simtest.Event{Kind: "plan-drain"})
	}
	if w.steps {
		for range 12 {
			sc.Events = append(sc.Events, simtest.Event{Kind: "plan-step"}, clients)
		}
	}
	sc.Events = append(sc.Events, simtest.Event{Kind: "plan-result"})
	return cfg, sc
}

// drainSeeds is the number of clusters. Without it the measurement is skipped.
func drainSeeds(t *testing.T) uint64 {
	t.Helper()
	text := os.Getenv("NORCA_SCHED_FLEET")
	if text == "" {
		t.Skip("a measurement: set NORCA_SCHED_FLEET to the number of clusters")
	}
	n, err := strconv.ParseUint(text, 10, 64)
	must.NoError(t, err)
	return n
}

// TestDrainPlan_Random compares the plan of one node with what the drain of it does.
func TestDrainPlan_Random(t *testing.T) {
	seeds := drainSeeds(t)
	for _, mode := range []string{"all at once", "one at a time", "with preemption"} {
		t.Run(mode, func(t *testing.T) {
			runs, wrongYes, wrongNo := 0, 0, 0
			for seed := range seeds {
				w := &drainWorld{nodes: 1, force: true, steps: mode == "one at a time"}
				cfg, sc := drainScenario(seed, mode == "with preemption", w)
				simtest.NewRunner(t, cfg, newSimApplier).Run(sc)
				if w.missing == nil {
					continue
				}
				runs++
				switch {
				case w.named == 0 && len(w.missing) > 0:
					wrongYes++
					t.Logf("seed %d: the plan names no work, and %v is missing", seed, w.missing)
				case w.named > 0 && len(w.missing) == 0:
					wrongNo++
					t.Logf("seed %d: the plan names %v, and no work is missing", seed, w.stuck)
				}
			}
			t.Logf("%d plans, %d say wrongly that all work has a place, %d that some has none", runs, wrongYes, wrongNo)
			must.Positive(t, runs)
			must.LessEq(t, 1+runs/50, wrongYes+wrongNo)
		})
	}
}

// TestDrainPlan_Several counts how often nodes that go together were promised the same
// place: they are drained with a plan without stuck work, and work is missing after it.
func TestDrainPlan_Several(t *testing.T) {
	seeds := drainSeeds(t)
	for _, nodes := range []int{2, 3} {
		for _, inTurn := range []bool{false, true} {
			t.Run(strconv.Itoa(nodes)+" nodes, in turn "+strconv.FormatBool(inTurn), func(t *testing.T) {
				several, wrong := 0, 0
				for seed := range seeds {
					w := &drainWorld{nodes: nodes, inTurn: inTurn}
					cfg, sc := drainScenario(seed, false, w)
					simtest.NewRunner(t, cfg, newSimApplier).Run(sc)
					if w.drained < 2 {
						continue
					}
					several++
					if len(w.missing) > 0 {
						wrong++
						t.Logf("seed %d: %v is missing", seed, w.missing)
					}
				}
				t.Logf("more than one node drained in %d clusters, work is missing in %d", several, wrong)
				must.Positive(t, several)
				must.LessEq(t, 1+several/20, wrong)
			})
		}
	}
}
