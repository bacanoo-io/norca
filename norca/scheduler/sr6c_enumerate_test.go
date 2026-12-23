// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The states of an allocation, of a node and the change of the job whose combinations
// TestSystemSched_Enumerate goes through.
var (
	enumAllocs = []string{"none", "running", "pending", "complete", "failed", "stopping", "stopped", "lost",
		"unknown", "expired", "back", "marked"}
	enumNodes   = []string{"ready", "tight", "mismatch", "ineligible", "drain", "down", "disconnected", "outside"}
	enumChanges = []string{"none", "destructive", "in place"}
)

// enumSlot is what a node has for one index of the group. old tells that it is of the version
// before the change.
type enumSlot struct {
	state string
	old   bool
}

type enumCase struct {
	jobType, change string
	parallel        int
	nodes           []string
	slots           [][]enumSlot // by node, then by index
}

func (c enumCase) String() string {
	var out []string
	for i, node := range c.nodes {
		out = append(out, fmt.Sprintf("%s%v", node, c.slots[i]))
	}
	return fmt.Sprintf("%s, change %s, max_parallel %d: %s", c.jobType, c.change, c.parallel, strings.Join(out, " "))
}

func enumSlots(change string) (out []enumSlot) {
	for _, state := range enumAllocs {
		out = append(out, enumSlot{state, false})
		if change != "none" && state != "none" {
			out = append(out, enumSlot{state, true})
		}
	}
	return out
}

type enumRun struct {
	enumCase
	*sr6Cluster
	job     *structs.Job
	nodesOf []*structs.Node
	first   map[string]*structs.Allocation // by node and index
	faults  []string
}

func (r *enumRun) fail(format string, args ...any) {
	r.faults = append(r.faults, fmt.Sprintf(format, args...))
}

func (r *enumRun) build() {
	job := sr6Job(r.jobType, "web")
	tg := job.TaskGroups[0]
	tg.Count, tg.MaxClientDisconnect = len(r.slots[0]), pointer.Of(time.Hour)
	if r.parallel > 0 {
		job.Update = structs.UpdateStrategy{MaxParallel: r.parallel, Stagger: 30 * time.Second}
	}
	stored := func(job *structs.Job) *structs.Job {
		r.register(job)
		out, err := r.State.JobByID(nil, job.Namespace, job.ID)
		must.NoError(r.t, err)
		return out
	}
	old := stored(job)
	r.job = old
	mismatch := slices.Contains(r.enumCase.nodes, "mismatch")
	if r.change != "none" {
		r.job = stored(sr6Change(old, func(j *structs.Job) {
			tg := j.TaskGroups[0]
			if r.change == "destructive" {
				tg.Tasks[0].Resources.CPU = 1500
			} else {
				tg.Tasks[0].KillTimeout++
			}
			if mismatch {
				tg.Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: "a", Operand: "="}}
			}
		}))
	}
	filler := affinityJob("filler", 1)
	filler.Priority = r.job.Priority // it is not preempted
	r.register(filler)
	must.NoError(r.t, r.State.UpsertNodePools(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.NodePool{{Name: "gpu"}}))

	eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: job.Type, JobID: job.ID,
		TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending, CreateTime: time.Now().UnixNano()}
	must.NoError(r.t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Evaluation{eval}))

	past := time.Now().Add(-3 * time.Hour)
	unknownAt := func(at time.Time) []*structs.AllocState {
		return []*structs.AllocState{{Field: structs.AllocStateFieldClientStatus, Value: structs.AllocClientStatusUnknown, Time: at}}
	}
	r.first = map[string]*structs.Allocation{}
	var allocs []*structs.Allocation
	for i, kind := range r.enumCase.nodes {
		zone, pool := "a", "default"
		switch kind {
		case "mismatch":
			zone = "b"
		case "outside":
			pool = "gpu"
		}
		node := sr6Node(r.t, r.Harness, "dc1", pool, zone)
		r.nodesOf = append(r.nodesOf, node)
		if kind == "tight" {
			allocs = append(allocs, affinityAlloc(filler, node, i, 2600))
		}
		for index, slot := range r.slots[i] {
			if slot.state == "none" {
				continue
			}
			of, cpu := r.job, r.job.TaskGroups[0].Tasks[0].Resources.CPU
			if slot.old {
				of, cpu = old, 500
			}
			a := affinityAlloc(of, node, index, cpu)
			a.Name = structs.AllocName(of.Name, "web", uint(index))
			a.CreateTime, a.ModifyTime = past.UnixNano(), past.UnixNano()
			switch slot.state {
			case "pending", "complete", "failed":
				a.ClientStatus = slot.state
			case "stopping", "stopped", "lost":
				a.DesiredStatus = structs.AllocDesiredStatusStop
				if slot.state == "stopped" {
					a.ClientStatus = structs.AllocClientStatusComplete
				} else if slot.state == "lost" {
					a.ClientStatus = structs.AllocClientStatusLost
				}
			case "unknown":
				a.ClientStatus, a.AllocStates = structs.AllocClientStatusUnknown, unknownAt(time.Now().Add(-time.Minute))
			case "expired":
				a.ClientStatus, a.AllocStates = structs.AllocClientStatusUnknown, unknownAt(past)
			case "back":
				a.AllocStates = unknownAt(time.Now().Add(-time.Minute))
			case "marked":
				a.DesiredTransition.Migrate = pointer.Of(true)
			}
			allocs = append(allocs, a)
			r.first[fmt.Sprintf("%d/%d", i, index)] = a
		}
	}
	must.NoError(r.t, r.State.UpsertAllocs(structs.MsgTypeTestSetup, r.NextIndex(), allocs))
	for i, kind := range r.enumCase.nodes {
		id := r.nodesOf[i].ID
		switch kind {
		case "ineligible":
			must.NoError(r.t, r.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, r.NextIndex(), id, structs.NodeSchedulingIneligible, 0, nil, false))
		case "drain":
			must.NoError(r.t, r.State.UpdateNodeDrain(structs.MsgTypeTestSetup, r.NextIndex(), id,
				&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}, false, 0, nil, nil, ""))
		case "down", "disconnected":
			must.NoError(r.t, r.State.UpdateNodeStatus(structs.MsgTypeTestSetup, r.NextIndex(), id, kind, 0, nil))
		}
	}
}

func (r *enumRun) allocs() []*structs.Allocation {
	all, err := r.State.AllocsByJob(nil, r.job.Namespace, r.job.ID, true)
	must.NoError(r.t, err)
	return all
}

// run evaluates the job until nothing waits any more, and lets the clients report between.
func (r *enumRun) run() (last *structs.Evaluation) {
	more := 0
	for round := 0; ; round++ {
		evals, err := r.State.EvalsByJob(nil, r.job.Namespace, r.job.ID)
		must.NoError(r.t, err)
		var next *structs.Evaluation
		waiting := 0
		for _, eval := range evals {
			if eval.Status == structs.EvalStatusPending && eval.TriggeredBy != structs.EvalTriggerMaxDisconnectTimeout {
				waiting++
				if next == nil || evalDue(eval).Before(evalDue(next)) {
					next = eval
				}
			}
		}
		if waiting > 1 {
			r.fail("%d evaluations wait", waiting)
		}
		if next == nil {
			// One more finds the room of what the clients have ended, and another one
			// changes nothing
			if more++; more < 3 {
				next = &structs.Evaluation{ID: uuid.Generate(), Namespace: r.job.Namespace, Priority: 50, Type: r.job.Type, JobID: r.job.ID,
					TriggeredBy: structs.EvalTriggerNodeUpdate, Status: structs.EvalStatusPending, CreateTime: time.Now().UnixNano()}
				must.NoError(r.t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Evaluation{next}))
			} else {
				return last
			}
		}
		if round > 14 {
			r.fail("no end")
			return last
		}
		time.Sleep(time.Until(evalDue(next)))
		before := map[string]*structs.Allocation{}
		for _, a := range r.allocs() {
			before[a.ID] = a
		}
		plans, created := len(r.Plans), len(r.CreateEvals)
		must.NoError(r.t, sr6Factory(r.job.Type)(hclog.NewNullLogger(), make(chan any, 100), r.Snapshot(), r.Harness).Process(next))
		last = r.Evals[len(r.Evals)-1]
		write := []*structs.Evaluation{}
		for _, eval := range r.CreateEvals[created:] {
			if eval.Status == structs.EvalStatusBlocked {
				for _, other := range evals {
					if other.Status == structs.EvalStatusBlocked {
						other = other.Copy()
						other.Status = structs.EvalStatusCancelled
						write = append(write, other)
					}
				}
			}
			write = append(write, eval)
		}
		if len(write) > 0 {
			must.NoError(r.t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), write))
		}
		must.NoError(r.t, r.State.UpsertEvals(structs.MsgTypeTestSetup, r.NextIndex(), []*structs.Evaluation{last.Copy()}))

		if len(r.Plans) > plans {
			r.checkPlan(r.Plans[len(r.Plans)-1], before)
			after, changed := r.Plans[len(r.Plans)-1], false
			for _, list := range after.NodeAllocation {
				changed = changed || len(list) > 0
			}
			for _, list := range after.NodeUpdate { // one whose node went down is lost after its stop
				changed = changed || slices.ContainsFunc(list, func(a *structs.Allocation) bool { return !before[a.ID].TerminalStatus() })
			}
			if more == 2 && changed {
				r.fail("the last evaluation still changes something")
			}
		}
		r.clients()
	}
}

// clients reports: what is to run runs, what is to stop has ended.
func (r *enumRun) clients() {
	var updates []*structs.Allocation
	for _, a := range r.allocs() {
		i := slices.IndexFunc(r.nodesOf, func(n *structs.Node) bool { return n.ID == a.NodeID })
		if r.enumCase.nodes[i] == "down" || r.enumCase.nodes[i] == "disconnected" || a.ClientTerminalStatus() || a.ClientStatus == structs.AllocClientStatusUnknown {
			continue
		}
		update := a.Copy()
		update.ClientStatus = structs.AllocClientStatusRunning
		if a.ServerTerminalStatus() {
			update.ClientStatus = structs.AllocClientStatusComplete
		}
		updates = append(updates, update)
	}
	must.NoError(r.t, r.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, r.NextIndex(), updates))
}

// checkPlan checks one plan: an update that has no place stops nothing, and the limit holds.
func (r *enumRun) checkPlan(plan *structs.Plan, before map[string]*structs.Allocation) {
	updated := 0
	for i, node := range r.nodesOf {
		for _, stop := range plan.NodeUpdate[node.ID] {
			if stop.DesiredDescription != allocUpdating {
				continue
			}
			updated++
			replaced := slices.ContainsFunc(plan.NodeAllocation[node.ID], func(a *structs.Allocation) bool { return a.PreviousAllocation == stop.ID })
			if !replaced && r.enumCase.nodes[i] != "mismatch" {
				r.fail("n%d: stopped for an update without a new one", i)
			}
		}
	}
	if r.parallel > 0 && updated > r.parallel {
		r.fail("%d updated at once", updated)
	}
}

// check compares the end with what the documentation says.
func (r *enumRun) check(last *structs.Evaluation) {
	waits := 0
	for i, kind := range r.enumCase.nodes {
		for index, slot := range r.slots[i] {
			key := fmt.Sprintf("%d/%d", i, index)
			first := r.first[key]
			var live, made []*structs.Allocation
			for _, a := range r.allocs() {
				if a.NodeID != r.nodesOf[i].ID || a.GroupIndex() != fmt.Sprintf("web[%d]", index) {
					continue
				}
				if !a.TerminalStatus() {
					live = append(live, a)
				}
				if first == nil || a.ID != first.ID {
					made = append(made, a)
				}
			}
			isLive := slices.Contains([]string{"running", "pending", "back"}, slot.state)
			gone := slices.Contains([]string{"complete", "failed", "stopping", "stopped", "lost"}, slot.state)
			toStop := slot.state == "marked" || slot.state == "expired"
			outdated := slot.old && r.change == "destructive" || slot.old && kind == "mismatch"
			want := "" // same, new, nothing
			switch kind {
			case "ready", "tight", "mismatch":
				canPlace := kind == "ready" || kind == "tight" && r.change != "destructive" || kind == "mismatch" && r.change == "none"
				needs := false // a new allocation
				switch {
				case slot.state == "unknown":
					want = "same"
				case isLive && !outdated:
					want = "same"
				case isLive && kind == "tight":
					want = "same"
					waits++
				case isLive, slot.state == "none":
					needs = true
				case r.jobType == structs.JobTypeSystem:
					needs = true
				case gone || toStop: // of a sysbatch job
					needs = slot.old && r.change == "destructive"
				}
				if want == "" {
					want = "nothing"
					if needs && canPlace {
						want = "new"
					} else if needs && kind == "tight" {
						waits++
					}
				}
			case "ineligible", "drain":
				want = "nothing"
				if isLive || slot.state == "unknown" {
					want = "same"
				}
			case "down":
				want = "nothing"
				if slot.state == "unknown" {
					want = "same"
				}
			case "disconnected":
				want = "nothing"
				if isLive || slot.state == "unknown" {
					want = "same"
				}
				if slot.state == "marked" || slot.state == "expired" {
					want = ""
				}
			case "outside":
				want = "nothing"
				if slot.state == "unknown" {
					want = ""
				}
			}
			got := "nothing"
			switch {
			case len(live) > 1:
				got = fmt.Sprintf("%d live", len(live))
			case len(live) == 1 && first != nil && live[0].ID == first.ID:
				got = "same"
				current := live[0].Job.JobModifyIndex == r.job.JobModifyIndex
				takes := (kind == "ready" || kind == "tight" || kind == "mismatch" && r.change == "none") && isLive && !outdated
				if takes && !current {
					got = "same, not updated in place"
				}
			case len(live) == 1:
				got = "new"
				if live[0].Job.JobModifyIndex != r.job.JobModifyIndex {
					got = "new of the old version"
				}
			}
			if want != "" && got != want {
				r.fail("n%d[%d]: %s, want %s", i, index, got, want)
			}
			if most := 1; len(made) > most {
				r.fail("n%d[%d]: %d new allocations", i, index, len(made))
			}
		}
	}
	if q := last.QueuedAllocations["web"]; q != waits {
		r.fail("%d queued, want %d", q, waits)
	}
	evals, _ := r.State.EvalsByJob(nil, r.job.Namespace, r.job.ID)
	blocked := slices.ContainsFunc(evals, func(e *structs.Evaluation) bool { return e.Status == structs.EvalStatusBlocked })
	if waits > 0 && !blocked {
		r.fail("nothing waits for room")
	}
}

func runEnumCase(t *testing.T, c enumCase) (faults []string) {
	synctest.Test(t, func(t *testing.T) {
		r := &enumRun{enumCase: c, sr6Cluster: newSR6Cluster(t, 0)}
		r.build()
		last := r.run()
		if len(r.faults) == 0 {
			r.check(last)
		}
		faults = r.faults
	})
	return faults
}

// Every combination of the state and the version of the allocations of a group, of two nodes,
// and of the change of the job, with count 1. With count 2 those of one node. By default
// only every 97th.
func TestSystemSched_Enumerate(t *testing.T) {
	step := 97
	if n, err := strconv.Atoi(os.Getenv("NORCA_SCHED_STEP")); err == nil {
		step = n
	}
	const shards = 4
	for shard := range shards {
		t.Run(fmt.Sprint(shard), func(t *testing.T) {
			t.Parallel()
			n, ran := 0, 0
			kinds, examples := map[string]int{}, map[string]string{}
			try := func(c enumCase) {
				if n++; n%step != 0 || n/step%shards != shard {
					return
				}
				ran++
				for _, fault := range runEnumCase(t, c) {
					kinds[fault]++
					if kinds[fault] <= 3 {
						examples[fault] += "\n    " + c.String()
					}
				}
			}
			for _, jobType := range []string{structs.JobTypeSystem, structs.JobTypeSysBatch} {
				for _, change := range enumChanges {
					slots := enumSlots(change)
					for _, parallel := range []int{0, 1} {
						if change != "destructive" && parallel == 1 {
							continue
						}
						for _, kind := range enumNodes {
							for _, a := range slots {
								for _, b := range slots {
									try(enumCase{jobType, change, parallel, []string{kind}, [][]enumSlot{{a, b}}})
									for _, other := range enumNodes {
										try(enumCase{jobType, change, parallel, []string{kind, other}, [][]enumSlot{{a}, {b}}})
									}
								}
							}
						}
					}
				}
			}
			t.Logf("%d of %d cases", ran, n)
			for fault, count := range kinds {
				t.Errorf("%d times %s, such as%s", count, fault, examples[fault])
			}
		})
	}
}
