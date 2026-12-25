// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// biState is a state in which an allocation of a batch job can be left.
type biState struct {
	name  string
	alloc func(*structs.Allocation)
	node  string // the status of its node, ready when it is empty
	older bool   // it belongs to the version before

	did   bool // it did the work of its index
	runs  bool // it goes on running, unless it is stopped
	waits bool // it has the index, or waits for its client, without running
	asks  bool // alone, it gets one that runs in its place
	cut   bool // its work is interrupted: with interrupted = "fail" it is not done again
}

// biDesired makes an allocation one that the servers stopped.
func biDesired(status, description string) func(*structs.Allocation) {
	return func(a *structs.Allocation) { a.DesiredStatus, a.DesiredDescription = status, description }
}

// biStates returns the states of the table of the rule for batch work.
func biStates(now time.Time) []biState {
	const stop, evict, run = structs.AllocDesiredStatusStop, structs.AllocDesiredStatusEvict, structs.AllocDesiredStatusRun
	both := func(change ...func(*structs.Allocation)) func(*structs.Allocation) {
		return func(a *structs.Allocation) {
			for _, c := range change {
				c(a)
			}
		}
	}
	runs := func(*structs.Allocation) {}
	gaveUp := func(a *structs.Allocation) {
		rvFailedAt(now.Add(-time.Hour))(a)
		a.RescheduleTracker = &structs.RescheduleTracker{Events: []*structs.RescheduleEvent{{RescheduleTime: now.Add(-2 * time.Hour).UnixNano()}}}
	}
	back := func(a *structs.Allocation) {
		rvUnknownSince(now.Add(-time.Minute))(a)
		a.ClientStatus = structs.AllocClientStatusRunning
	}
	unstarted := both(rvScaledDown, func(a *structs.Allocation) {
		a.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: now,
			Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskReceived), structs.NewTaskEvent(structs.TaskKilling), structs.NewTaskEvent(structs.TaskKilled)}}}
	})
	asked := both(rvScaledDown, func(a *structs.Allocation) { a.DesiredTransition.ForceReschedule = pointer.Of(true) })
	return []biState{
		{name: "never started", asks: true, alloc: unstarted},
		{name: "never started, its client", asks: true, alloc: both(unstarted, biDesired(run, ""))},
		{name: "killed, asked for", asks: true, alloc: asked},
		{name: "killed by its client, asked for", asks: true, alloc: both(asked, biDesired(run, ""))},
		{name: "done", alloc: rvDone, did: true},
		{name: "done, preempted", alloc: both(rvDone, biDesired(evict, "")), did: true},
		{name: "done, not needed", alloc: both(rvDone, biDesired(stop, allocNotNeeded)), did: true},
		{name: "killed, preempted", asks: true, cut: true, alloc: both(rvScaledDown, biDesired(evict, ""))},
		{name: "killed, drained", asks: true, cut: true, alloc: both(rvScaledDown, biDesired(stop, allocMigrating))},
		{name: "killed, not needed", asks: true, cut: true, alloc: rvScaledDown},
		{name: "killed by its client", asks: true, cut: true, alloc: both(rvScaledDown, biDesired(run, ""))},
		{name: "killed by its client, down", asks: true, cut: true, alloc: both(rvScaledDown, biDesired(run, "")), node: structs.NodeStatusDown},
		{name: "lost before", asks: true, cut: true, alloc: rvStoppedLost(now.Add(-time.Minute))},
		{name: "runs", alloc: runs, runs: true},
		{name: "pending", alloc: func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusPending }, runs: true},
		{name: "migrates", asks: true, cut: true, alloc: rvMigrating, runs: true},
		{name: "node down", asks: true, cut: true, alloc: runs, node: structs.NodeStatusDown},
		{name: "failed, due", asks: true, alloc: rvFailedAt(now.Add(-time.Hour)), waits: true},
		{name: "failed, later", alloc: rvFailedAt(now), waits: true},
		{name: "failed, gave up", alloc: gaveUp, waits: true},
		{name: "goes away", alloc: runs, node: structs.NodeStatusDisconnected, waits: true},
		{name: "away", alloc: rvUnknownSince(now.Add(-time.Second)), node: structs.NodeStatusDisconnected, waits: true},
		{name: "away, due", asks: true, alloc: rvUnknownSince(now.Add(-10 * time.Minute)), node: structs.NodeStatusDisconnected, waits: true},
		{name: "away, expired", asks: true, cut: true, alloc: rvUnknownSince(now.Add(-2 * time.Hour)), node: structs.NodeStatusDisconnected},
		{name: "back", alloc: back, node: structs.NodeStatusReady, runs: true},
		{name: "older, runs", asks: true, alloc: runs, older: true, runs: true},
		{name: "older, done", asks: true, alloc: rvDone, older: true},
	}
}

func biJob(count int, interrupted string) *structs.Job {
	job := rvJob(count, rvMaxDisconnect(time.Hour))
	job.Type, job.Version = structs.JobTypeBatch, 1
	job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 1, Interval: 24 * time.Hour, Delay: 30 * time.Second, DelayFunction: "constant",
		Interrupted: interrupted}
	return job
}

// biIndex is what the group has at one index.
type biIndex struct {
	states []biState
	linked bool // the second one replaces the first one
}

func (x biIndex) String() string {
	names := make([]string, 0, len(x.states))
	for _, s := range x.states {
		names = append(names, s.name)
	}
	if x.linked {
		return "[" + strings.Join(names, " -> ") + "]"
	}
	return "[" + strings.Join(names, " | ") + "]"
}

// biOptions returns all that one index can have of at most two allocations.
func biOptions(states []biState, pairs bool) []biIndex {
	options := []biIndex{{}}
	for _, one := range states {
		options = append(options, biIndex{states: []biState{one}})
		if !pairs {
			continue
		}
		for _, two := range states {
			options = append(options, biIndex{states: []biState{one, two}}, biIndex{states: []biState{one, two}, linked: true})
		}
	}
	return options
}

// biGroup is a group with these indexes; those from count on are above it.
type biGroup struct {
	job, before *structs.Job
	count       int
	now         time.Time
	indexes     []biIndex
}

// allocs returns the allocations of the group, by their state, and the nodes.
func (g biGroup) allocs() ([]*structs.Allocation, map[string]biState, map[string]*structs.Node) {
	var allocs []*structs.Allocation
	states, nodes := map[string]biState{}, map[string]*structs.Node{}
	for i, index := range g.indexes {
		var first *structs.Allocation
		for n, s := range index.states {
			job := g.job
			if s.older {
				job = g.before
			}
			a := &structs.Allocation{ID: fmt.Sprintf("%d-%d", i, n), Namespace: job.Namespace, JobID: job.ID, Job: job, TaskGroup: "web",
				Name: structs.AllocName(job.ID, "web", uint(i)), NodeID: fmt.Sprintf("node-%d-%d", i, n), CreateIndex: uint64(10 + n),
				CreateTime: g.now.Add(time.Duration(n-3) * time.Second).UnixNano(), DesiredStatus: structs.AllocDesiredStatusRun, ClientStatus: structs.AllocClientStatusRunning}
			s.alloc(a)
			if s.node != "" {
				nodes[a.NodeID] = &structs.Node{ID: a.NodeID, Status: s.node}
			}
			if n == 1 && index.linked {
				rvReplacedBy(first, a)
			}
			first, states[a.ID] = a, s
			allocs = append(allocs, a)
		}
	}
	return allocs, states, nodes
}

// run reconciles the group.
func (g biGroup) run(allocs []*structs.Allocation, nodes map[string]*structs.Node) *reconcileResults {
	r := NewAllocReconciler(hclog.NewNullLogger(), rvUpdateFn, true, g.job.ID, g.job, nil, allocs, nodes, rvEvalID, 50, true)
	r.now = g.now
	r.simulated = true
	return r.Compute()
}

// biResult is what the plan does with one index: how many runs it asks for, and which
// allocations it stops.
type biResult struct {
	asked int
	stops string
}

// results returns what the plan does with each index.
func (g biGroup) results(r *reconcileResults) map[int]biResult {
	out := map[int]biResult{}
	asked := func(name string) {
		i := int(structs.AllocIndexFromName(name, g.job.ID, "web"))
		out[i] = biResult{out[i].asked + 1, out[i].stops}
	}
	var stopped []string
	for _, p := range r.place {
		asked(p.name)
	}
	for _, u := range r.destructiveUpdate {
		asked(u.placeName)
		stopped = append(stopped, u.stopAlloc.ID)
	}
	for _, s := range r.stop {
		stopped = append(stopped, s.alloc.ID)
	}
	slices.Sort(stopped)
	for _, id := range stopped {
		var i, n int
		_, _ = fmt.Sscanf(id, "%d-%d", &i, &n)
		out[i] = biResult{out[i].asked, out[i].stops + fmt.Sprint(n)}
	}
	return out
}

// check holds the plan against the sentence: each index below the count is done, lives, or
// is asked for exactly once, and no finished work runs again. Nothing above the count is
// asked for or goes on.
func (g biGroup) check() string {
	allocs, states, nodes := g.allocs()
	r := g.run(allocs, nodes)
	results := g.results(r)
	for i, index := range g.indexes {
		res := results[i]
		done, live, waiting := false, 0, 0
		if len(index.states) == 1 && i < g.count && g.asks(index.states[0]) != (res.asked == 1) {
			return fmt.Sprintf("[%d] alone, %q: %d asked for", i, index.states[0].name, res.asked)
		}
		for n, s := range index.states {
			done = done || s.did
			if strings.Contains(res.stops, fmt.Sprint(n)) {
				if strings.Count(res.stops, fmt.Sprint(n)) > 1 {
					return fmt.Sprintf("[%d] is stopped twice", i)
				}
				if s.did {
					return fmt.Sprintf("finished work of [%d] is stopped", i)
				}
				continue
			}
			if states[fmt.Sprintf("%d-%d", i, n)].runs {
				live++
			} else if s.waits {
				waiting++
			}
		}
		switch {
		case i >= g.count && (res.asked > 0 || live > 0):
			return fmt.Sprintf("[%d] is above the count: %d asked for, %d run", i, res.asked, live)
		case i >= g.count:
		case done && (res.asked > 0 || live > 0):
			return fmt.Sprintf("the work of [%d] is done: %d asked for, %d run", i, res.asked, live)
		case done:
		case res.asked+live > 1:
			return fmt.Sprintf("[%d] has more than one: %d asked for, %d run", i, res.asked, live)
		case g.isCut(index) && res.asked > 0:
			return fmt.Sprintf("the work of [%d] was interrupted: %d asked for", i, res.asked)
		case res.asked+live+waiting == 0 && !g.hasCut(index):
			return fmt.Sprintf("[%d] has none", i)
		}
	}
	return g.checkNext(allocs, nodes, r)
}

func (g biGroup) holds() bool { return g.job.TaskGroups[0].ReschedulePolicy.HoldsInterrupted() }

// asks returns whether something is placed for an allocation that is alone at its index.
// While interrupted work is not done again, one whose client is away has no replacement.
func (g biGroup) asks(s biState) bool {
	return s.asks && !(g.holds() && (s.cut || s.name == "away, due"))
}

// isCut returns whether the work of the index was interrupted and is not done again: that
// tells the newest allocation of the version, but for one that still waits and was not replaced:
// the other one was not needed any more. No server places one of an older version as a
// replacement, so nothing is asked of such a pair.
func (g biGroup) isCut(x biIndex) bool {
	if x.linked && x.states[1].older {
		return false
	}
	if !x.linked && slices.ContainsFunc(x.states, func(s biState) bool { return s.waits && !s.older }) {
		return false
	}
	for _, s := range slices.Backward(x.states) {
		if !s.older {
			return g.holds() && s.cut
		}
	}
	return false
}

func (g biGroup) hasCut(x biIndex) bool {
	return g.holds() && slices.ContainsFunc(x.states, func(s biState) bool { return s.cut })
}

// checkNext applies the plan and reconciles again a minute later, when the delays of those that
// failed are over: what was asked for runs, and nobody asks for the same again.
func (g biGroup) checkNext(allocs []*structs.Allocation, nodes map[string]*structs.Node, r *reconcileResults) string {
	before := g.results(r)
	allocs = biApply(g.job, allocs, r)
	g.now = g.now.Add(time.Minute)
	results := g.results(g.run(allocs, nodes))
	run, done := map[int]int{}, map[int]bool{}
	for _, a := range allocs {
		i := int(a.Index())
		done[i] = done[i] || a.DidWork(g.job)
		if !a.TerminalStatus() && a.ClientStatus != structs.AllocClientStatusUnknown {
			run[i]++
		}
	}
	for i := range g.indexes {
		switch asked := results[i].asked; {
		case asked > 0 && g.isCut(g.indexes[i]):
			return fmt.Sprintf("[%d] was interrupted, later %d are asked for", i, asked)
		case before[i].asked > 0 && (asked > 0 || run[i] != 1):
			return fmt.Sprintf("[%d] was asked for, then %d run and %d more are asked for", i, run[i], asked)
		case asked > 1 || asked > 0 && (done[i] || run[i] > 0 || i >= g.count):
			return fmt.Sprintf("[%d] later: done %v, %d run, %d asked for", i, done[i], run[i], asked)
		}
	}
	return ""
}

// biApply returns the allocations as they are after the plan: what it stops was stopped, what
// it asks for runs.
func biApply(job *structs.Job, allocs []*structs.Allocation, r *reconcileResults) []*structs.Allocation {
	byID := make(map[string]*structs.Allocation, len(allocs))
	for _, a := range allocs {
		a = a.CopySkipJob()
		for _, changed := range []map[string]*structs.Allocation{r.disconnectUpdates, r.reconnectUpdates, r.attributeUpdates} {
			if changed[a.ID] != nil {
				a = changed[a.ID].CopySkipJob()
			}
		}
		byID[a.ID] = a
	}
	stop := func(a *structs.Allocation, status, description string) {
		a = byID[a.ID]
		a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, description
		switch {
		case status != "":
			a.ClientStatus = status
		case !a.TerminalStatus() || a.ClientStatus == structs.AllocClientStatusRunning || a.ClientStatus == structs.AllocClientStatusPending:
			rvScaledDown(a)
			a.DesiredDescription = description
		}
	}
	place := func(name string, prev *structs.Allocation) {
		a := &structs.Allocation{ID: name + " next", Namespace: job.Namespace, JobID: job.ID, Job: job, TaskGroup: "web", Name: name, NodeID: name,
			CreateIndex: 100, CreateTime: time.Now().UnixNano(), DesiredStatus: structs.AllocDesiredStatusRun, ClientStatus: structs.AllocClientStatusRunning}
		byID[a.ID] = a
		if prev != nil {
			rvReplacedBy(byID[prev.ID], a)
		}
	}
	for _, s := range r.stop {
		stop(s.alloc, s.clientStatus, s.statusDescription)
	}
	for _, u := range r.destructiveUpdate {
		stop(u.stopAlloc, "", allocUpdating)
		place(u.placeName, u.stopAlloc)
	}
	for _, p := range r.place {
		place(p.name, p.previousAlloc)
	}
	return slices.Collect(maps.Values(byID))
}

func (g biGroup) String() string {
	return fmt.Sprintf("count %d, %v", g.count, g.indexes)
}

// biEach calls do with each combination of one of the options for each index.
func biEach(options [][]biIndex, do func([]biIndex)) {
	at := make([]biIndex, len(options))
	var next func(int)
	next = func(i int) {
		if i == len(options) {
			do(at)
			return
		}
		for _, o := range options[i] {
			at[i] = o
			next(i + 1)
		}
	}
	next(0)
}

// Each state of the table, alone and with a second one of the same index, for a group with
// one index and one above the count, and the states alone for groups with two and three.
func TestReconciler_BatchByIndex(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	states := biStates(now)
	all, single := biOptions(states, true), biOptions(states, false)
	few := biOptions(slices.DeleteFunc(slices.Clone(states), func(s biState) bool {
		return !slices.Contains([]string{"done", "killed, not needed", "lost before", "runs", "failed, gave up", "away", "older, runs"}, s.name)
	}), true)

	for name, tc := range map[string]struct {
		count   int
		options [][]biIndex
	}{
		"count 0, two":               {0, [][]biIndex{all}},
		"count 1, two and one above": {1, [][]biIndex{all, single}},
		"count 2, one each":          {2, [][]biIndex{single, single, single}},
		"count 2, two of a few":      {2, [][]biIndex{few, few, single[:2]}},
		"count 3, one of a few":      {3, [][]biIndex{single, single, single, single[:2]}},
	} {
		for _, interrupted := range []string{structs.RescheduleInterruptedRerun, structs.RescheduleInterruptedFail} {
			t.Run(name+", "+interrupted, func(t *testing.T) {
				ci.Parallel(t)
				g := biGroup{job: biJob(tc.count, interrupted), count: tc.count, now: now}
				g.before = g.job.Copy()
				g.before.Version, g.before.JobModifyIndex = 0, g.job.JobModifyIndex-1
				failed, seen := map[string]int{}, 0
				biEach(tc.options, func(indexes []biIndex) {
					seen++
					g.indexes = indexes
					if text := g.check(); text != "" {
						if failed[text]++; failed[text] == 1 {
							t.Errorf("%v: %s", g, text)
						}
					}
				})
				t.Logf("%d groups, failed: %v", seen, failed)
			})
		}
	}
}

// What the plan does with an index does not depend on the others: it is the same as in a
// group that has nothing else.
func TestReconciler_BatchIndexesAreIndependent(t *testing.T) {
	ci.Parallel(t)
	for _, interrupted := range []string{structs.RescheduleInterruptedRerun, structs.RescheduleInterruptedFail} {
		t.Run(interrupted, func(t *testing.T) {
			ci.Parallel(t)
			biIndependent(t, biJob(3, interrupted))
		})
	}
}

func biIndependent(t *testing.T, job *structs.Job) {
	t.Helper()
	now := time.Now()
	options := biOptions(biStates(now), true)
	before := job.Copy()
	before.Version, before.JobModifyIndex = 0, job.JobModifyIndex-1
	group := func(indexes ...biIndex) map[int]biResult {
		g := biGroup{job: job, before: before, count: 3, now: now, indexes: indexes}
		allocs, _, nodes := g.allocs()
		return g.results(g.run(allocs, nodes))
	}
	alone := make([][4]biResult, len(options))
	for o, option := range options {
		for i := range 4 {
			indexes := make([]biIndex, 4)
			indexes[i] = option
			alone[o][i] = group(indexes...)[i]
		}
	}
	for o := range options {
		at := [4]int{o, (o*7 + 3) % len(options), (o*31 + 11) % len(options), (o*101 + 29) % len(options)}
		for range 25 {
			for i := range at {
				at[i] = (at[i] + 37*(i+1) + i) % len(options)
			}
			indexes := []biIndex{options[at[0]], options[at[1]], options[at[2]], options[at[3]]}
			got, want := group(indexes...), map[int]biResult{}
			for i := range at {
				if r := alone[at[i]][i]; r != (biResult{}) {
					want[i] = r
				}
			}
			if !maps.Equal(want, got) {
				t.Fatalf("%v: %v, each index alone: %v", indexes, got, want)
			}
		}
	}
	must.Positive(t, len(options))
}

// The work of web[0] and web[2] is done. The clients of web[1] and web[4] are back, both are
// marked to migrate, and their replacements have just failed; the client of web[3] is away.
// Each name that the plan places is one whose work is not done.
func TestBatchSched_PlacementKeepsItsIndex(t *testing.T) {
	ci.Parallel(t)
	for range 20 {
		h := NewHarness(t)
		nodes := []*structs.Node{mock.Node(), mock.Node(), mock.Node()}
		for _, n := range nodes {
			must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		}
		now := time.Now()
		must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[2].ID, structs.NodeStatusDisconnected, now.Unix(), nil))
		job := modelJob(5, rvMaxDisconnect(2*time.Minute))
		job.Type = structs.JobTypeBatch
		job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Delay: 5 * time.Second, DelayFunction: "constant", Unlimited: true}
		must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
		job, err := h.State.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)

		alloc := func(index, node int, change ...func(*structs.Allocation)) *structs.Allocation {
			a := rvAlloc(job, index, change...)
			a.NodeID = nodes[node].ID
			return a
		}
		back := func(a *structs.Allocation) {
			rvUnknownSince(now.Add(-15 * time.Second))(a)
			a.ClientStatus = structs.AllocClientStatusRunning
		}
		back1, failed1 := alloc(1, 1, back, rvMigrating), alloc(1, 0, rvFailedAt(now))
		back4, failed4 := alloc(4, 1, back, rvMigrating), alloc(4, 0, rvFailedAt(now))
		rvReplacedBy(back1, failed1)
		rvReplacedBy(back4, failed4)
		must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{
			alloc(0, 0, rvDone), back1, failed1, alloc(2, 0, rvDone), alloc(3, 2, rvUnknownSince(now)), back4, failed4,
		}))
		eval := &structs.Evaluation{Namespace: job.Namespace, ID: uuid.Generate(), Priority: 50, Type: job.Type,
			TriggeredBy: structs.EvalTriggerNodeUpdate, JobID: job.ID, Status: structs.EvalStatusPending}
		must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
		must.NoError(t, h.Process(NewBatchScheduler, eval))
		for _, plan := range h.Plans {
			for _, a := range placedAllocs(plan) {
				must.True(t, a.EvalID != eval.ID || a.Index() == 1 || a.Index() == 4, must.Sprintf("%s is placed", a.Name))
			}
		}
	}
}

// A service job has web[1] twice, and the client of web[2] is away. One web[1] migrates. No
// index is free, so its replacement keeps the name: it does not get that of web[0], which runs.
func TestServiceSched_DoubledIndexWithoutAFreeOne(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	nodes := []*structs.Node{mock.Node(), mock.Node()}
	for _, n := range nodes {
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
	}
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[1].ID, structs.NodeStatusDisconnected, time.Now().Unix(), nil))
	job := modelJob(3, rvMaxDisconnect(time.Hour))
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	job, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	allocs := []*structs.Allocation{rvAlloc(job, 0), rvAlloc(job, 1), rvAlloc(job, 1, rvMigrating), rvAlloc(job, 2, rvUnknownSince(time.Now()))}
	for i, a := range allocs {
		a.NodeID = nodes[i/3].ID
	}
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
	eval := &structs.Evaluation{Namespace: job.Namespace, ID: uuid.Generate(), Priority: 50, Type: job.Type,
		TriggeredBy: structs.EvalTriggerNodeDrain, JobID: job.ID, Status: structs.EvalStatusPending}
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(t, h.Process(NewServiceScheduler, eval))
	var placed []uint
	for _, a := range placedAllocs(h.Plans[0]) {
		if a.EvalID == eval.ID {
			placed = append(placed, a.Index())
		}
	}
	must.Eq(t, []uint{1}, placed)
}

// web[0] was preempted, and its client was lost before it stopped it. What was placed for it
// failed. With stop_after_client_disconnect the client may still do the work, so nothing
// else does it until that time and the kill timeout are over.
func TestReconciler_BatchIndexWaitsForALostClient(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for name, tc := range map[string]struct {
		lost   time.Duration // ago
		other  func(*structs.Allocation)
		placed []int
	}{
		"failed":               {lost: time.Second, other: rvFailedAt(now.Add(-time.Hour)), placed: []int{}},
		"failed, client ended": {lost: time.Hour, other: rvFailedAt(now.Add(-time.Hour)), placed: []int{0}},
		"stopped by a drain":   {lost: time.Second, other: func(a *structs.Allocation) { rvScaledDown(a); a.DesiredDescription = allocMigrating }, placed: []int{}},
		"runs":                 {lost: time.Second, other: func(*structs.Allocation) {}, placed: []int{}},
	} {
		t.Run(name, func(t *testing.T) {
			job := rvJob(1, rvStopAfter(time.Minute))
			job.Type = structs.JobTypeBatch
			lost, other := rvAlloc(job, 0, rvStoppedLost(now.Add(-tc.lost))), rvAlloc(job, 0, tc.other)
			lost.CreateIndex, other.CreateIndex = 1, 2
			r := rvCase{job: job, allocs: []*structs.Allocation{lost, other}, nodes: rvNodes(structs.NodeStatusDown, lost)}.run(t)
			must.Eq(t, tc.placed, rvPlaced(r))
			if len(tc.placed) == 0 {
				for _, stop := range r.stop {
					must.Eq(t, lost.ID, stop.alloc.ID, must.Sprint("the other one is stopped"))
				}
			}
			evals := r.desiredFollowupEvals["web"]
			must.Eq(t, tc.lost == time.Second, len(evals) == 1, must.Sprint("an evaluation comes when the time is over"))
		})
	}
}
