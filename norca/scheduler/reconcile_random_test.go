// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"maps"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-version"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The settings of TestServiceSched_Random. dt.sh hands every variable that
// begins with NORCA_SCHED_ to the container.
const (
	randomMode    = "NORCA_SCHED_PROP_MODE"     // plain, gate or tight; all three when it is empty
	randomSeed    = "NORCA_SCHED_PROP_SEED"     // the first seed, default 1
	randomRuns    = "NORCA_SCHED_PROP_RUNS"     // how many seeds, default 200
	randomTime    = "NORCA_SCHED_TIME"          // run random seeds of each mode for this long instead, for example 2m
	randomNoScale = "NORCA_SCHED_PROP_NO_SCALE" // set: no scaling
	randomTrace   = "NORCA_SCHED_PROP_TRACE"    // set: log the steps of every run, not only of a failed one
)

const randomNodes = 8

// randomRun is one job on a small cluster and what happened to it.
type randomRun struct {
	t       *testing.T
	h       *Harness
	mode    string
	rng     *rand.Rand // decides what happens
	ids     *rand.Rand // the IDs of the evaluations: they decide the order of the nodes
	nodes   []*structs.Node
	version int

	runningCount int    // how many ran at least when a version began to wait
	runningMost  int    // and how many may
	lastSettled  int    // allocations after the last event
	lastDoubled  int    // how many of them were unknown, with the index of one that runs
	lastVersion  uint64 // the version of the job at that time
	createEvals  int    // evaluations of the harness that are stored
	followed     bool   // the last evaluation made one that runs at once

	steps    []string
	failures []string        // kinds, the first one ends the run
	noted    map[string]bool // kinds that are counted and do not fail
}

func (r *randomRun) logf(format string, args ...any) {
	r.steps = append(r.steps, fmt.Sprintf(format, args...))
}

func (r *randomRun) fail(kind, format string, args ...any) {
	r.failures = append(r.failures, kind)
	r.logf("!! %s: %s", kind, fmt.Sprintf(format, args...))
}

func (r *randomRun) evalID() string {
	b := make([]byte, 16)
	r.ids.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// randomPlanner stores a plan as the servers do: they drop what a stop does not
// need, and write the nodes of the plan in any order. Here the seed gives the
// order, so that a run can be repeated.
type randomPlanner struct{ *randomRun }

func (p randomPlanner) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, State, error) {
	now := time.Now().UTC().UnixNano()
	index := p.h.NextIndex()
	req := structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Job: plan.Job},
		Deployment:         plan.Deployment, DeploymentUpdates: plan.DeploymentUpdates, EvalID: plan.EvalID,
	}
	inOrder := func(allocs map[string][]*structs.Allocation, do func(*structs.Allocation)) {
		nodes := slices.Sorted(maps.Keys(allocs))
		p.ids.Shuffle(len(nodes), func(i, j int) { nodes[i], nodes[j] = nodes[j], nodes[i] })
		for _, node := range nodes {
			for _, a := range allocs[node] {
				do(a)
			}
		}
	}
	inOrder(plan.NodeUpdate, func(a *structs.Allocation) {
		diff := *a.AllocationDiff()
		diff.ModifyTime = now
		req.AllocsStopped = append(req.AllocsStopped, &diff)
	})
	inOrder(plan.NodeAllocation, func(a *structs.Allocation) { req.AllocsUpdated = append(req.AllocsUpdated, a) })
	updateCreateTimestamp(req.AllocsUpdated, now)
	result := &structs.PlanResult{NodeUpdate: plan.NodeUpdate, NodeAllocation: plan.NodeAllocation, AllocIndex: index}
	return result, nil, p.h.State.UpsertPlanResults(structs.MsgTypeTestSetup, index, &req)
}

func (randomPlanner) UpdateEval(*structs.Evaluation) error  { return nil }
func (randomPlanner) CreateEval(*structs.Evaluation) error  { return nil }
func (randomPlanner) ReblockEval(*structs.Evaluation) error { return nil }

func (p randomPlanner) ServersMeetMinimumVersion(v *version.Version, all bool) bool {
	return p.h.ServersMeetMinimumVersion(v, all)
}

func (r *randomRun) job() *structs.Job {
	job, err := r.h.State.JobByID(nil, "default", "job")
	must.NoError(r.t, err)
	return job
}

// deployment returns the deployment of the version of the job, nil for none.
func (r *randomRun) deployment() *structs.Deployment {
	d, err := r.h.State.LatestDeploymentByJobID(nil, "default", "job")
	must.NoError(r.t, err)
	if d == nil || d.JobVersion != r.job().Version {
		return nil
	}
	return d
}

// allocs returns all allocations of the job, in an order that the random IDs do
// not change.
func (r *randomRun) allocs() []*structs.Allocation {
	allocs, err := r.h.State.AllocsByJob(nil, "default", "job", true)
	must.NoError(r.t, err)
	slices.SortFunc(allocs, func(a, b *structs.Allocation) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if a.CreateIndex != b.CreateIndex {
			return int(a.CreateIndex) - int(b.CreateIndex)
		}
		return strings.Compare(a.NodeID, b.NodeID)
	})
	return allocs
}

func (r *randomRun) ready(id string) bool {
	n, err := r.h.State.NodeByID(nil, id)
	must.NoError(r.t, err)
	return n.Status == structs.NodeStatusReady
}

// waitsForPromotion returns whether the allocation is a canary of a group that
// is not promoted.
func (r *randomRun) waitsForPromotion(a *structs.Allocation) bool {
	if a.DeploymentID == "" || !a.DeploymentStatus.IsCanary() {
		return false
	}
	d, err := r.h.State.DeploymentByID(nil, a.DeploymentID)
	must.NoError(r.t, err)
	return d != nil && !d.TaskGroups["web"].Promoted
}

// show writes the allocations that are not stopped, as index (c for a canary),
// version, client status, health and deployment, and the deployment.
func (r *randomRun) show() string {
	var b strings.Builder
	for _, a := range r.allocs() {
		if a.ServerTerminalStatus() {
			continue
		}
		health, canary, in := "?", "", ""
		if a.DeploymentStatus.IsHealthy() {
			health = "H"
		} else if a.DeploymentStatus.IsUnhealthy() {
			health = "U"
		}
		if r.waitsForPromotion(a) {
			canary = "c"
		}
		if a.DeploymentID != "" {
			in = " d" + a.DeploymentID[:4]
		}
		fmt.Fprintf(&b, " [%d%s v%d %s %s%s]", a.Index(), canary, a.Job.Version, a.ClientStatus, health, in)
	}
	if d := r.deployment(); d != nil && d.TaskGroups["web"] != nil {
		s := d.TaskGroups["web"]
		fmt.Fprintf(&b, " deployment %s %s total=%d canaries=%d/%d promoted=%v healthy=%d added=%d", d.ID[:4], d.Status,
			s.DesiredTotal, len(s.PlacedCanaries), s.DesiredCanaries, s.Promoted, s.HealthyAllocs, s.ScaleAdded)
	}
	return b.String()
}

// evaluate runs one evaluation of the job, lets the clients start and stop what
// it says, and returns whether the plan changed something.
func (r *randomRun) evaluate() (changed bool) {
	maxParallel := r.job().TaskGroups[0].Update.MaxParallel
	notHealthy, away := map[string]bool{}, 0
	if d := r.deployment(); d != nil {
		byID := map[string]*structs.Allocation{}
		for _, a := range r.allocs() {
			byID[a.ID] = a
		}
		for _, a := range byID {
			// One whose client is away has its place until another one takes it
			replaced := a.ClientStatus == structs.AllocClientStatusUnknown && a.IsReplaced(byID[a.NextAllocation])
			if a.DeploymentID == d.ID && !a.TerminalStatus() && !a.DeploymentStatus.IsHealthy() && !replaced {
				notHealthy[a.ID] = true
				if !r.ready(a.NodeID) {
					away++
				}
			}
		}
	}

	running, unknown, failed, _ := r.count()
	beyond := max(0, running+unknown+failed-r.job().TaskGroups[0].Count)

	eval := &structs.Evaluation{
		Namespace: "default", ID: r.evalID(), Priority: 50, Type: structs.JobTypeService,
		TriggeredBy: structs.EvalTriggerJobRegister, JobID: "job", Status: structs.EvalStatusPending,
	}
	must.NoError(r.t, r.h.State.UpsertEvals(structs.MsgTypeTestSetup, r.h.NextIndex(), []*structs.Evaluation{eval}))
	plans := len(r.h.Plans)
	must.NoError(r.t, r.h.Process(NewServiceScheduler, eval))
	r.followed = false
	for ; r.createEvals < len(r.h.CreateEvals); r.createEvals++ {
		wait := r.h.CreateEvals[r.createEvals].WaitUntil
		r.followed = r.followed || !wait.IsZero() && time.Until(wait) <= rescheduleWindowSize
		must.NoError(r.t, r.h.State.UpsertEvals(structs.MsgTypeTestSetup, r.h.NextIndex(),
			[]*structs.Evaluation{r.h.CreateEvals[r.createEvals].Copy()}))
	}

	for _, plan := range r.h.Plans[plans:] {
		if plan.IsNoOp() {
			continue
		}
		changed = true
		// One that is not healthy gives its place back when it is stopped, but its
		// replacement in the deployment takes it
		stopped, updated, placed := 0, 0, 0
		replaced := map[string]bool{}
		for _, allocs := range plan.NodeAllocation {
			placed += len(allocs)
			for _, a := range allocs {
				replaced[a.PreviousAllocation] = a.DeploymentID != ""
			}
		}
		for _, allocs := range plan.NodeUpdate {
			for _, a := range allocs {
				stopped++
				if !replaced[a.ID] {
					delete(notHealthy, a.ID)
				}
				if a.DesiredDescription == allocUpdating {
					updated++
				}
			}
		}
		r.logf("  plan: stop %d (updated %d), write %d ->%s", stopped, updated, placed, r.show())
		for _, u := range plan.DeploymentUpdates {
			r.logf("  plan: deployment %s -> %s", u.DeploymentID[:4], u.Status)
		}
		// One whose client is away, beyond the count of the group, has no place
		held := len(notHealthy) - min(away, beyond)
		if maxParallel > 0 && updated > max(0, maxParallel-held) {
			r.fail("max_parallel", "%d updated, max_parallel is %d and %d were not healthy", updated, maxParallel, held)
		}
	}

	var reports []*structs.Allocation
	for _, a := range r.allocs() {
		up := a.Copy()
		switch {
		case a.ClientStatus == structs.AllocClientStatusPending && !a.TerminalStatus() && r.ready(a.NodeID):
			up.ClientStatus = structs.AllocClientStatusRunning
		case a.ClientStatus == structs.AllocClientStatusRunning && a.ServerTerminalStatus():
			up.ClientStatus = structs.AllocClientStatusComplete
		default:
			continue
		}
		reports = append(reports, up)
	}
	r.report(reports)
	return changed
}

// report writes what the clients say. A failed allocation of an active
// deployment is allowed to be rescheduled, as the deployment watcher does it.
func (r *randomRun) report(allocs []*structs.Allocation) {
	if len(allocs) == 0 {
		return
	}
	must.NoError(r.t, r.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, r.h.NextIndex(), allocs))
	allowed := map[string]*structs.DesiredTransition{}
	d := r.deployment()
	for _, a := range allocs {
		if a.ClientStatus == structs.AllocClientStatusFailed && d != nil && d.Active() && a.DeploymentID == d.ID {
			allowed[a.ID] = &structs.DesiredTransition{Reschedule: pointer.Of(true)}
		}
	}
	r.transition(allowed)
}

func (r *randomRun) transition(allocs map[string]*structs.DesiredTransition) {
	if len(allocs) > 0 {
		must.NoError(r.t, r.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, r.h.NextIndex(), allocs, nil))
	}
}

// count returns the allocations that have a place in the group: those that run,
// those that are unknown and not replaced, and those that failed and wait. doubled is
// how many of the unknown ones have the index of one that runs.
func (r *randomRun) count() (running, unknown, failed, doubled int) {
	byID := map[string]*structs.Allocation{}
	names, away := map[string]int{}, map[string]int{}
	allocs := r.allocs()
	for _, a := range allocs {
		byID[a.ID] = a
	}
	for _, a := range allocs {
		switch {
		case r.waitsForPromotion(a):
		case a.ClientStatus == structs.AllocClientStatusFailed && !a.ServerTerminalStatus():
			failed++
		case a.TerminalStatus():
		case a.ClientStatus == structs.AllocClientStatusUnknown:
			if !a.IsReplaced(byID[a.NextAllocation]) {
				unknown++
				away[a.Name]++
			}
		default:
			running++
			names[a.Name]++
			if names[a.Name] == 2 {
				r.logf("  (two allocations %s)", a.Name)
			}
		}
	}
	for name, n := range away {
		if names[name] > 0 {
			doubled += n
		}
	}
	return running, unknown, failed, doubled
}

// room returns whether a ready node has no allocation, so that one more fits.
func (r *randomRun) room() bool {
	if r.mode != "tight" {
		return true
	}
	used := map[string]bool{}
	for _, a := range r.allocs() {
		used[a.NodeID] = used[a.NodeID] || !a.TerminalStatus()
	}
	return slices.ContainsFunc(r.nodes, func(n *structs.Node) bool { return r.ready(n.ID) && !used[n.ID] })
}

// settle evaluates the job until nothing changes, and checks the counts.
func (r *randomRun) settle(event string) {
	r.logf("%s", event)
	evals := 0
	for ; evals < 15; evals++ {
		before, followed := len(r.allocs()), r.followed
		if !r.evaluate() {
			break
		}
		if evals == 0 || followed || len(r.allocs()) == before {
			continue
		}
		// On a server nothing starts this second evaluation.
		if d := r.deployment(); d != nil && d.Status == structs.DeploymentStatusSuccessful {
			r.fail("place-after-success", "%s", r.show())
		} else {
			r.fail("late-place", "%s", r.show())
		}
	}
	if evals == 15 {
		r.fail("never-empty", "15 evaluations, and the plan still changes something")
	}

	job, d := r.job(), r.deployment()
	running, unknown, failed, doubled := r.count()
	all, want := running+unknown+failed, job.TaskGroups[0].Count
	gate := d != nil && d.WaitsForApproval()
	limit := want
	if gate {
		limit = max(want, r.runningMost)
	}
	if running > limit {
		r.fail("over", "%d run, at most %d may:%s", running, limit, r.show())
	}
	holds := !gate && d != nil && (d.Status == structs.DeploymentStatusPaused || d.Status == structs.DeploymentStatusFailed ||
		hasUnpromotedCanaries(d.TaskGroups["web"]))
	switch {
	case !r.room():
	case gate && all < r.runningCount:
		r.fail("under-gate", "%d of the %d of what runs:%s", all, r.runningCount, r.show())
	// One of two with the same index goes when the client of the other one is back, also
	// while the deployment holds the free index
	case holds && r.lastVersion == job.Version && all < min(want, r.lastSettled-r.lastDoubled):
		r.fail("held-under", "%d, there were %d:%s", all, r.lastSettled, r.show())
	case !gate && !holds && all < want:
		r.fail("under", "%d of %d:%s", all, want, r.show())
	}
	r.lastSettled, r.lastDoubled, r.lastVersion = all, doubled, job.Version
}

// healthy reports a share of the allocations of the deployment as healthy.
func (r *randomRun) healthy(share int) {
	d := r.deployment()
	if d == nil || !d.Active() || d.WaitsForApproval() {
		return
	}
	var reports []*structs.Allocation
	for _, a := range r.allocs() {
		if a.DeploymentID != d.ID || a.ClientStatus != structs.AllocClientStatusRunning || a.TerminalStatus() ||
			a.DeploymentStatus.HasHealth() || r.rng.Intn(100) >= share {
			continue
		}
		reports = append(reports, randomHealth(a, true))
	}
	r.report(reports)
}

func randomHealth(a *structs.Allocation, healthy bool) *structs.Allocation {
	up := a.Copy()
	if up.DeploymentStatus == nil {
		up.DeploymentStatus = &structs.AllocDeploymentStatus{}
	}
	up.DeploymentStatus.Healthy = pointer.Of(healthy)
	up.DeploymentStatus.Timestamp = time.Now()
	return up
}

func (r *randomRun) promote() {
	d := r.deployment()
	if d == nil || !d.Active() || !d.RequiresPromotion() {
		return
	}
	err := r.h.State.UpdateDeploymentPromotion(structs.MsgTypeTestSetup, r.h.NextIndex(), &structs.ApplyDeploymentPromoteRequest{
		DeploymentPromoteRequest: structs.DeploymentPromoteRequest{DeploymentID: d.ID, All: true},
	})
	r.logf("  promoted: %v", err == nil)
}

func (r *randomRun) setDeployment(status string) {
	d := r.deployment()
	if d == nil || !d.Active() {
		return
	}
	update := &structs.DeploymentStatusUpdate{DeploymentID: d.ID, Status: status}
	if d.WaitsForApproval() {
		update.Gate = d.Gate.Copy()
		update.Gate.Decision = structs.DeploymentGateApproved
	}
	must.NoError(r.t, r.h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, r.h.NextIndex(),
		&structs.DeploymentStatusUpdateRequest{DeploymentUpdate: update}))
}

// setNode changes the status of a node. A client that comes back reports.
func (r *randomRun) setNode(n *structs.Node, status string) {
	must.NoError(r.t, r.h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, r.h.NextIndex(), n.ID, status, time.Now().UnixNano(), nil))
	if status != structs.NodeStatusReady {
		return
	}
	var reports []*structs.Allocation
	for _, a := range r.allocs() {
		if a.NodeID != n.ID || a.ClientStatus != structs.AllocClientStatusUnknown && a.ClientStatus != structs.AllocClientStatusPending {
			continue
		}
		up := a.Copy()
		up.ClientStatus = structs.AllocClientStatusRunning
		if a.ServerTerminalStatus() {
			up.ClientStatus = structs.AllocClientStatusComplete
		}
		reports = append(reports, up)
	}
	r.report(reports)
}

func (r *randomRun) nodesBack() {
	for _, n := range r.nodes {
		if !r.ready(n.ID) {
			r.setNode(n, structs.NodeStatusReady)
		}
	}
}

// some returns about a third of the running allocations.
func (r *randomRun) some() []*structs.Allocation {
	var some []*structs.Allocation
	for _, a := range r.allocs() {
		if !a.TerminalStatus() && a.ClientStatus == structs.AllocClientStatusRunning && r.rng.Intn(3) == 0 {
			some = append(some, a)
		}
	}
	return some
}

// register stores a new version of the job, and returns what it is. While a version
// waits for its approval the next one waits too.
func (r *randomRun) register(gated bool) string {
	d := r.deployment()
	waits := d != nil && d.WaitsForApproval()
	job := r.job().Copy()
	if !waits {
		// An index that never had an allocation, or whose last one was not needed any
		// more, waits for the approval
		group, last, had := r.job().TaskGroups[0], map[uint]*structs.Allocation{}, map[uint]bool{}
		for _, a := range r.allocs() {
			if old := last[a.Index()]; !r.waitsForPromotion(a) && (old == nil || old.CreateIndex < a.CreateIndex) {
				last[a.Index()] = a
			}
		}
		for index, a := range last {
			if index < uint(group.Count) && (!a.ServerTerminalStatus() || a.DesiredDescription != allocNotNeeded) {
				had[index] = true
			}
		}
		r.runningCount, r.runningMost = len(had), group.Count
		// During a deployment the version may not have all of its count yet, or
		// still more of the version before
		if d != nil && d.Active() || d != nil && d.Status == structs.DeploymentStatusFailed {
			r.runningCount, r.runningMost = min(len(had), r.lastSettled), max(group.Count, r.lastSettled)
		}
	}
	r.version++
	job.TaskGroups[0].Tasks[0].Env = map[string]string{"V": strconv.Itoa(r.version)}
	if r.rng.Intn(2) == 0 {
		job.TaskGroups[0].Count = 1 + r.rng.Intn(5)
	}
	job.Gated = waits || r.mode != "plain" && gated
	must.NoError(r.t, r.h.State.UpsertJob(structs.MsgTypeTestSetup, r.h.NextIndex(), nil, job))
	return fmt.Sprintf("new version, count %d, gated %v", job.TaskGroups[0].Count, job.Gated)
}

// event lets one random thing happen and returns what it was, "" for nothing.
func (r *randomRun) event() string {
	d, group := r.deployment(), r.job().TaskGroups[0]
	waits := d != nil && d.WaitsForApproval()
	switch r.rng.Intn(14) {
	case 0, 1:
		down := 0
		for _, n := range r.nodes {
			if !r.ready(n.ID) {
				down++
			}
		}
		if down > 3 || down > len(r.nodes)-2 {
			return ""
		}
		n := r.nodes[r.rng.Intn(len(r.nodes))]
		for _, a := range r.allocs() { // rather one with an allocation
			if !a.TerminalStatus() && r.rng.Intn(3) == 0 {
				n = r.nodes[slices.IndexFunc(r.nodes, func(n *structs.Node) bool { return n.ID == a.NodeID })]
			}
		}
		status := structs.NodeStatusDown
		if group.MaxClientDisconnect != nil {
			status = structs.NodeStatusDisconnected
		}
		r.setNode(n, status)
		return "node " + status
	case 2:
		r.nodesBack()
		return "all nodes back"
	case 3:
		migrate := map[string]*structs.DesiredTransition{}
		for _, a := range r.some() {
			migrate[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
		}
		r.transition(migrate)
		return fmt.Sprintf("migrate %d", len(migrate))
	case 4:
		var reports []*structs.Allocation
		for _, a := range r.some() {
			up := a.Copy()
			if a.DeploymentID != "" {
				up = randomHealth(a, false)
			}
			up.ClientStatus = structs.AllocClientStatusFailed
			up.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, Failed: true, FinishedAt: time.Now()}}
			reports = append(reports, up)
		}
		r.report(reports)
		return fmt.Sprintf("fail %d", len(reports))
	case 5, 6, 7:
		r.healthy(60)
		return "some healthy"
	case 8:
		r.healthy(100)
		r.promote()
		return "all healthy, promote"
	case 9:
		if d == nil || !d.Active() || waits {
			return ""
		}
		status := structs.DeploymentStatusPaused
		if d.Status == structs.DeploymentStatusPaused {
			status = structs.DeploymentStatusRunning
		} else if r.rng.Intn(4) == 0 {
			status = structs.DeploymentStatusFailed
		}
		r.setDeployment(status)
		return "deployment " + status
	case 10:
		// The rules of Job.Scale: during a deployment only up, and not
		// while canaries wait
		count := 1 + r.rng.Intn(5)
		if os.Getenv(randomNoScale) != "" || waits || d != nil && d.Active() &&
			(count <= group.Count || hasUnpromotedCanaries(d.TaskGroups["web"])) {
			return ""
		}
		_, err := r.h.State.ScaleJob(structs.MsgTypeTestSetup, r.h.NextIndex(), "default", "job", "web", count, time.Now().UnixNano())
		must.NoError(r.t, err)
		return fmt.Sprintf("scale to %d", count)
	case 11, 12:
		gated := r.rng.Intn(2) == 0
		if gated && r.mode != "plain" && !waits && r.rng.Intn(2) == 0 {
			// The gated version comes in the middle of a rollout
			r.settle(r.register(false))
			r.healthy(60)
			r.settle("some healthy")
		}
		return r.register(gated)
	default:
		if !waits {
			return ""
		}
		r.setDeployment(structs.DeploymentStatusRunning)
		return "approve"
	}
}

// end heals everything: the deployment has to end, and the count of the job
// runs, all of its last version.
func (r *randomRun) end() {
	d := r.deployment()
	if d != nil && d.Status == structs.DeploymentStatusFailed {
		return
	}
	group := r.job().TaskGroups[0]
	if r.mode == "tight" && group.Count+group.Update.Canary > len(r.nodes) {
		return
	}
	r.nodesBack()
	if d != nil && (d.Status == structs.DeploymentStatusPaused || d.WaitsForApproval()) {
		r.setDeployment(structs.DeploymentStatusRunning)
	}
	r.settle("END: all nodes back, the deployment goes on")
	for i := 0; i < 14 && len(r.failures) == 0; i++ {
		r.healthy(100)
		r.promote()
		r.settle("END: all healthy")
	}
	if len(r.failures) > 0 {
		return
	}
	if d := r.deployment(); d != nil && d.Active() {
		r.fail("deployment-hangs", "%s", r.show())
	}
	live, names := 0, map[string]bool{}
	for _, a := range r.allocs() {
		if a.TerminalStatus() {
			continue
		}
		live++
		if names[a.Name] {
			r.noted["same-name"] = true
		}
		names[a.Name] = true
		if a.Job.Version != r.job().Version {
			r.fail("old-version", "%s", r.show())
		}
	}
	if live != group.Count {
		r.fail("end-count", "%d of %d:%s", live, group.Count, r.show())
	}
}

func runRandom(t *testing.T, mode string, seed int64) *randomRun {
	r := &randomRun{
		t: t, h: NewHarness(t), mode: mode, noted: map[string]bool{},
		rng: rand.New(rand.NewSource(seed)), ids: rand.New(rand.NewSource(^seed)),
	}
	r.h.Planner = randomPlanner{r}
	nodes := randomNodes
	if mode == "tight" {
		nodes = 4 + r.rng.Intn(3)
	}
	for i := range nodes {
		n := mock.Node()
		n.ID = fmt.Sprintf("%08d-0000-0000-0000-000000000000", i)
		must.NoError(t, r.h.State.UpsertNode(structs.MsgTypeTestSetup, r.h.NextIndex(), n))
		r.nodes = append(r.nodes, n)
	}

	canaries := []int{0, 0, 1, 2, 4}
	job := rvJob(1+r.rng.Intn(4), rvUpdate(1+r.rng.Intn(3), canaries[r.rng.Intn(len(canaries))]))
	job.Namespace = "default"
	group := job.TaskGroups[0]
	if r.rng.Intn(3) == 0 {
		rvMaxDisconnect(time.Hour)(group)
	}
	group.ReschedulePolicy.Delay = 0
	group.Tasks[0].Resources.CPU, group.Tasks[0].Resources.MemoryMB = 10, 10
	if mode == "tight" {
		group.Tasks[0].Resources.CPU = 2500 // one fits on a node
	}
	must.NoError(t, r.h.State.UpsertJob(structs.MsgTypeTestSetup, r.h.NextIndex(), nil, job))
	r.settle(fmt.Sprintf("register: count %d, max_parallel %d, canary %d, max_client_disconnect %v",
		group.Count, group.Update.MaxParallel, group.Update.Canary, group.MaxClientDisconnect != nil))
	r.healthy(100)
	r.settle("all healthy")

	for i := 0; i < 14 && len(r.failures) == 0; i++ {
		if event := r.event(); event != "" {
			r.settle(event)
		}
	}
	if len(r.failures) == 0 {
		r.end()
	}
	return r
}

// TestServiceSched_Random lets random things happen to a job with an update
// block, evaluates it with the whole scheduler until nothing changes, and checks
// after each of them:
//
//   - not more allocations run than the count, beside the canaries; at the gate
//     the larger count of the two versions;
//   - not fewer are there when a node has room, also while the deployment is
//     paused, failed, waits for its promotion or for the approval;
//   - an update does not take more places than max_parallel leaves;
//   - the first evaluation after an event places all: nothing starts another;
//   - the plan becomes empty;
//   - when all heals, the deployment ends, and the count of the last version runs.
func TestServiceSched_Random(t *testing.T) {
	t.Setenv("NORCA_TEST_LOG_LEVEL", "OFF")
	number := func(name string, value int64) int64 {
		if s := os.Getenv(name); s != "" {
			var err error
			value, err = strconv.ParseInt(s, 10, 64)
			must.NoError(t, err)
		}
		return value
	}
	first, runs := number(randomSeed, 1), number(randomRuns, 200)
	var limit time.Duration
	if s := os.Getenv(randomTime); s != "" {
		var err error
		limit, err = time.ParseDuration(s)
		must.NoError(t, err)
		first = number(randomSeed, time.Now().UnixNano()%(1<<40))
	}
	modes := []string{"plain", "gate", "tight"}
	if s := os.Getenv(randomMode); s != "" {
		must.SliceContains(t, modes, s)
		modes = []string{s}
	}

	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			start, done := time.Now(), int64(0)
			seeds, noted := map[string][]int64{}, map[string]int{}
			for ; limit == 0 && done < runs || time.Since(start) < limit; done++ {
				seed := first + done
				r := runRandom(t, mode, seed)
				for kind := range r.noted {
					noted[kind]++
				}
				if len(r.failures) > 0 {
					kind := r.failures[0]
					seeds[kind] = append(seeds[kind], seed)
					if len(seeds[kind]) <= 2 {
						t.Errorf("%s, mode %s, seed %d:\n%s", kind, mode, seed, strings.Join(r.steps, "\n"))
					}
				} else if os.Getenv(randomTrace) != "" {
					t.Logf("seed %d:\n%s", seed, strings.Join(r.steps, "\n"))
				}
			}
			t.Logf("SUMMARY %s: seeds %d to %d, failed %v, only counted %v", mode, first, first+done-1, seeds, noted)
		})
	}
}
