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

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The settings of TestReconciler_Model.
const (
	modelSeed  = "NORCA_SCHED_MODEL_SEED"  // the first seed, default 1
	modelRuns  = "NORCA_SCHED_MODEL_RUNS"  // how many seeds of each kind, default 100
	modelKind  = "NORCA_SCHED_MODEL_KIND"  // only this kind
	modelTrace = "NORCA_SCHED_MODEL_TRACE" // set: log the steps of every run
)

// modelRun is one job, with a clock of its own. TestServiceSched_Random evaluates the job
// after each event until nothing changes. Here only those evaluations run that a server
// makes, when it makes them: so a group for which nobody comes any more stays as it is, and
// the end of the run finds it.
type modelRun struct {
	t     *testing.T
	h     *Harness
	rng   *rand.Rand
	kind  string
	batch bool
	nodes []*structs.Node

	queue   []*structs.Evaluation // due
	delayed []*structs.Evaluation // wait for their time
	created int                   // evaluations of the harness that were looked at

	version int
	work    int                  // the version in which the work was last another one, or asked for again
	done    map[string]time.Time // when the work of a name was known to be done
	steps   []string
	failed  string
}

func (r *modelRun) logf(format string, args ...any) {
	r.steps = append(r.steps, fmt.Sprintf(format, args...))
}

func (r *modelRun) fail(kind, format string, args ...any) {
	if r.failed == "" {
		r.failed = kind
	}
	r.logf("!! %s: %s", kind, fmt.Sprintf(format, args...))
}

func (r *modelRun) job() *structs.Job {
	job, err := r.h.State.JobByID(nil, "default", "job")
	must.NoError(r.t, err)
	return job
}

func (r *modelRun) allocs() []*structs.Allocation {
	allocs, err := r.h.State.AllocsByJob(nil, "default", "job", true)
	must.NoError(r.t, err)
	return allocSet(allocsByID(allocs)).nameOrder()
}

func allocsByID(allocs []*structs.Allocation) map[string]*structs.Allocation {
	byID := make(map[string]*structs.Allocation, len(allocs))
	for _, a := range allocs {
		byID[a.ID] = a
	}
	return byID
}

// deployment returns the deployment of the version of the job, nil for none.
func (r *modelRun) deployment() *structs.Deployment {
	d, err := r.h.State.LatestDeploymentByJobID(nil, "default", "job")
	must.NoError(r.t, err)
	if d == nil || d.JobVersion != r.job().Version {
		return nil
	}
	return d
}

func (r *modelRun) show() string {
	var b strings.Builder
	for _, a := range r.allocs() {
		mark := ""
		if a.DeploymentStatus.IsCanary() {
			mark = "c"
		}
		health := "?"
		if a.DeploymentStatus.HasHealth() {
			health = map[bool]string{true: "H", false: "U"}[*a.DeploymentStatus.Healthy]
		}
		if a.ServerTerminalStatus() {
			health += " " + a.DesiredStatus
		}
		if a.RanSuccessfully() {
			health += " done"
		}
		before := "-"
		if a.PreviousAllocation != "" {
			before = a.PreviousAllocation[:4]
		}
		fmt.Fprintf(&b, " [%d%s v%d %s %s %s<%s]", a.Index(), mark, a.Job.Version, a.ClientStatus, health, a.ID[:4], before)
	}
	if d := r.deployment(); d != nil {
		s := d.TaskGroups["web"]
		fmt.Fprintf(&b, " deployment %s total=%d canaries=%d promoted=%v healthy=%d added=%d", d.Status, s.DesiredTotal,
			s.DesiredCanaries, s.Promoted, s.HealthyAllocs, s.ScaleAdded)
	}
	return b.String()
}

func (r *modelRun) due(trigger string) {
	r.queue = append(r.queue, &structs.Evaluation{
		ID: uuid.Generate(), Namespace: "default", Priority: 50, Type: r.job().Type, JobID: "job",
		TriggeredBy: trigger, Status: structs.EvalStatusPending,
	})
}

// process runs what is due, and lets the clients do what it says.
func (r *modelRun) process() {
	for n := 0; len(r.queue) > 0; n++ {
		if n > 40 {
			r.fail("never-ends", "40 evaluations, and there is one more")
			return
		}
		eval := r.queue[0]
		r.queue = r.queue[1:]
		r.run(eval)
		r.clients()
		time.Sleep(20 * time.Millisecond)
	}
}

// run runs one evaluation and returns whether its plan does something.
func (r *modelRun) run(eval *structs.Evaluation) bool {
	must.NoError(r.t, r.h.State.UpsertEvals(structs.MsgTypeTestSetup, r.h.NextIndex(), []*structs.Evaluation{eval}))
	plans := len(r.h.Plans)
	factory := Factory(NewServiceScheduler)
	if r.batch {
		factory = NewBatchScheduler
	}
	// Harness.Process starts a goroutine that never ends, which a bubble does not allow
	r.h.guard.set(r.h.State)
	must.NoError(r.t, factory(testlog.HCLogger(r.t), make(chan any, 100), r.h.Snapshot(), r.h).Process(eval))
	r.h.guard.check()
	done := eval.Copy()
	done.Status = structs.EvalStatusComplete
	must.NoError(r.t, r.h.State.UpsertEvals(structs.MsgTypeTestSetup, r.h.NextIndex(), []*structs.Evaluation{done}))

	for _, made := range r.h.CreateEvals[r.created:] {
		r.created++
		if made.WaitUntil.IsZero() {
			r.fail("blocked", "there is room for all, and an evaluation is blocked")
			continue
		}
		made = made.Copy()
		must.NoError(r.t, r.h.State.UpsertEvals(structs.MsgTypeTestSetup, r.h.NextIndex(), []*structs.Evaluation{made}))
		r.delayed = append(r.delayed, made)
	}
	changed := false
	for _, plan := range r.h.Plans[plans:] {
		changed = changed || !plan.IsNoOp()
		for _, stops := range plan.NodeUpdate {
			for _, a := range stops {
				r.logf("    stops %s %s %q", a.ID[:4], a.ClientStatus, a.DesiredDescription)
			}
		}
		for _, allocs := range plan.NodeAllocation {
			for _, a := range allocs {
				r.logf("    has %s %s, evaluation %q", a.ID[:4], a.ClientStatus, a.FollowupEvalID)
			}
		}
	}
	r.logf("  evaluation %s: changed %v ->%s", eval.TriggeredBy, changed, r.show())
	return changed
}

func (r *modelRun) ready(id string) bool {
	n, err := r.h.State.NodeByID(nil, id)
	must.NoError(r.t, err)
	return n.Status == structs.NodeStatusReady
}

// clients lets the clients that are connected start and stop what the servers say.
func (r *modelRun) clients() {
	var reports []*structs.Allocation
	for _, a := range r.allocs() {
		if !r.ready(a.NodeID) {
			continue
		}
		up := a.Copy()
		switch {
		case a.ClientStatus == structs.AllocClientStatusPending && !a.ServerTerminalStatus():
			up.ClientStatus = structs.AllocClientStatusRunning
			up.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning, StartedAt: time.Now()}}
		case (!a.ClientTerminalStatus() || a.ClientStatus == structs.AllocClientStatusLost) && a.ServerTerminalStatus():
			up.ClientStatus = structs.AllocClientStatusComplete
			up.TaskStates = map[string]*structs.TaskState{"web": taskKilled()}
			// Some work ends by itself just before the kill
			if r.batch && a.ClientStatus != structs.AllocClientStatusPending && r.rng.Intn(3) == 0 {
				modelEnd(up, false)
			}
		default:
			continue
		}
		reports = append(reports, up)
	}
	r.report(reports)
}

// report writes what the clients say, and makes the evaluations that Node.UpdateAlloc and
// the deployment watcher make for it.
func (r *modelRun) report(updates []*structs.Allocation) {
	if len(updates) == 0 {
		return
	}
	group, trigger := r.job().TaskGroups[0], ""
	before := allocsByID(r.allocs())
	for _, up := range updates {
		up.ModifyTime = time.Now().UnixNano()
		old := before[up.ID]
		if !up.TerminalStatus() && old.ClientStatus != structs.AllocClientStatusUnknown {
			continue
		}
		if up.ClientStatus == structs.AllocClientStatusFailed && old.FollowupEvalID == "" &&
			old.RescheduleEligible(group.ReschedulePolicy, time.Now()) {
			trigger = structs.EvalTriggerRetryFailedAlloc
		}
		if old.ClientStatus == structs.AllocClientStatusUnknown {
			trigger = structs.EvalTriggerReconnect
		}
		if trigger == "" && old.EndNeedsEval(up, r.job()) {
			trigger = structs.EvalTriggerAllocStop
		}
	}
	must.NoError(r.t, r.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, r.h.NextIndex(), updates))
	if trigger != "" {
		r.due(trigger)
	}
	r.watch(before)
}

// watch does what the deployment watcher does with changed allocations.
func (r *modelRun) watch(before map[string]*structs.Allocation) {
	d := r.deployment()
	if d == nil || !d.Active() {
		return
	}
	allowed, wake := map[string]*structs.DesiredTransition{}, false
	for _, a := range r.allocs() {
		if a.DeploymentID != d.ID {
			continue
		}
		switch old := before[a.ID]; {
		case (a.DeploymentStatus.IsUnhealthy() || failedAfterHealthy(a) && !a.ServerTerminalStatus() && a.NextAllocation == "") &&
			!a.RescheduleEligible(r.job().TaskGroups[0].ReschedulePolicy, time.Now()):
			r.logf("  the deployment fails")
			r.setDeployment(structs.DeploymentStatusFailed)
			return
		case a.DeploymentStatus.IsUnhealthy() && !a.DesiredTransition.ShouldReschedule():
			allowed[a.ID] = &structs.DesiredTransition{Reschedule: pointer.Of(true)}
		case a.DeploymentStatus.IsHealthy() && (old == nil || !old.DeploymentStatus.IsHealthy()):
			wake = true
		}
	}
	if len(allowed) > 0 {
		must.NoError(r.t, r.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, r.h.NextIndex(), allowed, nil))
	}
	if wake || len(allowed) > 0 {
		r.due(structs.EvalTriggerDeploymentWatcher)
	}
}

func (r *modelRun) setDeployment(status string) {
	must.NoError(r.t, r.h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, r.h.NextIndex(),
		&structs.DeploymentStatusUpdateRequest{DeploymentUpdate: &structs.DeploymentStatusUpdate{DeploymentID: r.deployment().ID, Status: status}}))
	if status != structs.DeploymentStatusPaused {
		r.due(structs.EvalTriggerDeploymentWatcher)
	}
}

// pass lets time go by, and runs what gets due.
func (r *modelRun) pass(d time.Duration) {
	until := time.Now().Add(d)
	for r.failed == "" {
		slices.SortStableFunc(r.delayed, func(a, b *structs.Evaluation) int { return a.WaitUntil.Compare(b.WaitUntil) })
		if len(r.delayed) == 0 || r.delayed[0].WaitUntil.After(until) {
			break
		}
		time.Sleep(time.Until(r.delayed[0].WaitUntil))
		eval := r.delayed[0].Copy()
		r.delayed = r.delayed[1:]
		r.logf("  %s", time.Now().Format("15:04:05"))
		r.queue = append(r.queue, eval)
		r.process()
	}
	time.Sleep(time.Until(until))
}

func (r *modelRun) setNode(id, status string) {
	must.NoError(r.t, r.h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, r.h.NextIndex(), id, status, time.Now().UnixNano(), nil))
	r.due(structs.EvalTriggerNodeUpdate)
	if status != structs.NodeStatusReady {
		return
	}
	var reports []*structs.Allocation
	for _, a := range r.allocs() {
		if a.NodeID == id && a.ClientStatus == structs.AllocClientStatusUnknown && !a.ServerTerminalStatus() {
			up := a.Copy()
			up.ClientStatus = structs.AllocClientStatusRunning
			if r.batch && r.rng.Intn(3) == 0 {
				modelEnd(up, false)
			}
			reports = append(reports, up)
		}
	}
	r.report(reports)
}

func modelEnd(up *structs.Allocation, failed bool) {
	up.ClientStatus = map[bool]string{true: structs.AllocClientStatusFailed, false: structs.AllocClientStatusComplete}[failed]
	state := taskFinished()
	state.Failed, state.StartedAt = failed, time.Now().Add(-time.Second)
	up.TaskStates = map[string]*structs.TaskState{"web": state}
}

// some returns a share of the allocations that run on a connected client.
func (r *modelRun) some(share int) []*structs.Allocation {
	var some []*structs.Allocation
	for _, a := range r.allocs() {
		if !a.TerminalStatus() && a.ClientStatus == structs.AllocClientStatusRunning && r.ready(a.NodeID) && r.rng.Intn(100) < share {
			some = append(some, a.Copy())
		}
	}
	return some
}

func (r *modelRun) healthy(share int) {
	d := r.deployment()
	if d == nil || !d.Active() {
		return
	}
	var reports []*structs.Allocation
	for _, a := range r.some(share) {
		if a.DeploymentID == d.ID && !a.DeploymentStatus.HasHealth() {
			reports = append(reports, randomHealth(a, true))
		}
	}
	r.report(reports)
}

func (r *modelRun) promote() {
	if d := r.deployment(); d != nil && d.Active() && d.RequiresPromotion() {
		err := r.h.State.UpdateDeploymentPromotion(structs.MsgTypeTestSetup, r.h.NextIndex(), &structs.ApplyDeploymentPromoteRequest{
			DeploymentPromoteRequest: structs.DeploymentPromoteRequest{DeploymentID: d.ID, All: true},
		})
		if err == nil {
			r.due(structs.EvalTriggerDeploymentWatcher)
		}
	}
}

// preempt does what a plan of another job does that needs the room.
func (r *modelRun) preempt() string {
	some := r.some(25)
	if len(some) == 0 {
		return ""
	}
	for _, a := range some {
		a.DesiredStatus, a.PreemptedByAllocation = structs.AllocDesiredStatusEvict, uuid.Generate()
		a.DesiredDescription = "Preempted by alloc ID " + a.PreemptedByAllocation
	}
	must.NoError(r.t, r.h.State.UpsertAllocs(structs.MsgTypeTestSetup, r.h.NextIndex(), some))
	r.due(structs.EvalTriggerPreemption)
	return fmt.Sprintf("preempt %d", len(some))
}

func (r *modelRun) event() string {
	group, d := r.job().TaskGroups[0], r.deployment()
	if r.rng.Intn(12) == 0 {
		return r.preempt()
	}
	if r.rng.Intn(25) == 0 {
		return r.stopAndStart()
	}
	if group.StopAfterClientDisconnect != nil && r.rng.Intn(12) == 0 {
		// The clients were away for some time, and nobody noticed
		reports := r.some(30)
		for _, up := range reports {
			up.ClientStatus = structs.AllocClientStatusComplete
			up.TaskStates = map[string]*structs.TaskState{"web": taskKilled()}
		}
		r.report(reports)
		return fmt.Sprintf("%d stopped by their clients", len(reports))
	}
	switch r.rng.Intn(16) {
	case 0, 1:
		down := 0
		for _, n := range r.nodes {
			if !r.ready(n.ID) {
				down++
			}
		}
		running := r.some(100)
		if down > 4 || len(running) == 0 {
			return ""
		}
		id, status := running[r.rng.Intn(len(running))].NodeID, structs.NodeStatusDown
		if group.MaxClientDisconnect != nil {
			status = structs.NodeStatusDisconnected
		}
		r.setNode(id, status)
		return "node " + status
	case 2:
		for _, n := range r.nodes {
			if !r.ready(n.ID) {
				r.setNode(n.ID, structs.NodeStatusReady)
				return "node back"
			}
		}
		return ""
	case 3:
		migrate := map[string]*structs.DesiredTransition{}
		for _, a := range r.some(30) {
			migrate[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
		}
		for _, a := range r.allocs() {
			if a.ClientStatus == structs.AllocClientStatusUnknown && !a.ServerTerminalStatus() && r.rng.Intn(2) == 0 {
				migrate[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
			}
		}
		if len(migrate) == 0 {
			return ""
		}
		must.NoError(r.t, r.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, r.h.NextIndex(), migrate, nil))
		r.due(structs.EvalTriggerNodeDrain)
		return fmt.Sprintf("migrate %d", len(migrate))
	case 4, 5:
		reports := r.some(40)
		for i, up := range reports {
			modelEnd(up, true)
			// As the client does it: the health is set once
			if up.DeploymentID != "" && !up.DeploymentStatus.HasHealth() {
				reports[i] = randomHealth(up, false)
			}
		}
		r.report(reports)
		return fmt.Sprintf("fail %d", len(reports))
	case 6, 7:
		if r.batch {
			reports := r.some(30)
			for _, up := range reports {
				modelEnd(up, false)
			}
			r.report(reports)
			return fmt.Sprintf("finish %d", len(reports))
		}
		r.healthy(60)
		return "some healthy"
	case 8, 9:
		r.healthy(100)
		r.promote()
		return "all healthy, promote"
	case 10:
		count := 1 + r.rng.Intn(5)
		if d != nil && d.Active() && (count <= group.Count || hasUnpromotedCanaries(d.TaskGroups["web"])) || count == group.Count {
			return ""
		}
		_, err := r.h.State.ScaleJob(structs.MsgTypeTestSetup, r.h.NextIndex(), "default", "job", "web", count, time.Now().UnixNano())
		must.NoError(r.t, err)
		r.due(structs.EvalTriggerScaling)
		return fmt.Sprintf("scale to %d", count)
	case 11:
		job := r.job().Copy()
		r.version++
		what := "new count"
		if r.rng.Intn(3) > 0 {
			what = "new tasks"
			r.work = r.version
			clear(r.done)
			job.TaskGroups[0].Tasks[0].Env = map[string]string{"V": strconv.Itoa(r.version)}
		}
		job.TaskGroups[0].Count = 1 + r.rng.Intn(5)
		upsert := r.h.State.UpsertJob
		if r.batch && r.rng.Intn(5) == 0 {
			what += ", new run"
			upsert, r.work = r.h.State.UpsertJobRerun, r.version
			clear(r.done)
		}
		must.NoError(r.t, upsert(structs.MsgTypeTestSetup, r.h.NextIndex(), nil, job))
		r.due(structs.EvalTriggerJobRegister)
		return fmt.Sprintf("version: %s, count %d", what, job.TaskGroups[0].Count)
	case 12:
		if d == nil || !d.Active() {
			return ""
		}
		status := structs.DeploymentStatusPaused
		if d.Status == structs.DeploymentStatusPaused {
			status = structs.DeploymentStatusRunning
		}
		r.setDeployment(status)
		return "deployment " + status
	default:
		wait := []time.Duration{2 * time.Second, 10 * time.Second, 40 * time.Second, 3 * time.Minute}[r.rng.Intn(4)]
		r.logf("pass %s", wait)
		r.pass(wait)
		return "passed"
	}
}

// check looks at the group after the evaluations of an event.
func (r *modelRun) check() {
	job := r.job()
	count, live := job.TaskGroups[0].Count, 0
	d := r.deployment()
	canarying := d != nil && hasUnpromotedCanaries(d.TaskGroups["web"])
	for _, a := range r.allocs() {
		switch {
		case canarying && a.DeploymentID == d.ID && a.DeploymentStatus.IsCanary():
		case !a.TerminalStatus() && a.ClientStatus != structs.AllocClientStatusUnknown:
			live++
		case r.batch && a.ClientStatus == structs.AllocClientStatusComplete && a.RanSuccessfully() && int(a.Job.Version) >= r.work:
			if _, ok := r.done[a.Name]; !ok {
				r.done[a.Name] = time.Now()
			}
		}
		// What was placed while nobody knew of the work may do it too
		if done, ok := r.done[a.Name]; ok && int(a.Job.Version) >= r.work && time.Unix(0, a.CreateTime).After(done) {
			r.fail("twice", "%s did its work, and another one was placed after that:%s", a.Name, r.show())
		}
	}
	if live > count {
		r.fail("over", "%d run, the count is %d:%s", live, count, r.show())
	}
	if d == nil || !d.Active() && d.Status != structs.DeploymentStatusFailed {
		r.checkLate(count)
	}
}

// doneNow returns the names whose work is done, also in an older version with the same tasks.
func (r *modelRun) doneNow() map[string]bool {
	done := map[string]bool{}
	for _, a := range r.allocs() {
		if r.batch && a.RanSuccessfully() && int(a.Job.Version) >= r.work {
			done[a.Name] = true
		}
	}
	return done
}

// stopAndStart stops the job and starts it again, sometimes with an evaluation between.
func (r *modelRun) stopAndStart() string {
	register := func(stop bool, trigger string) {
		job := r.job().Copy()
		r.version++
		job.Stop = stop
		if !stop {
			job.TaskGroups[0].Count = 1 + r.rng.Intn(5)
		}
		must.NoError(r.t, r.h.State.UpsertJob(structs.MsgTypeTestSetup, r.h.NextIndex(), nil, job))
		r.due(trigger)
	}
	register(true, structs.EvalTriggerJobDeregister)
	if r.rng.Intn(2) == 0 {
		r.process()
	}
	register(false, structs.EvalTriggerJobRegister)
	return "stop and start"
}

// checkMissing finds work of a batch job that nothing does any more: an index below the count
// is not done, live or failed.
func (r *modelRun) checkMissing() {
	names, count := r.doneNow(), r.job().TaskGroups[0].Count
	for _, a := range r.allocs() {
		if !a.ServerTerminalStatus() && (!a.ClientTerminalStatus() || a.ClientStatus == structs.AllocClientStatusFailed) {
			names[a.Name] = true
		}
	}
	for index := range count {
		if name := structs.AllocName("job", "web", uint(index)); !names[name] {
			r.fail("missing", "the work of %s is not done, and nobody does it:%s", name, r.show())
		}
	}
}

// checkLate finds a disconnected allocation that has no replacement though its delay is over
// and the group has a place for it. Without this check the end of max_client_disconnect
// would hide it.
func (r *modelRun) checkLate(count int) {
	byID, places := allocsByID(r.allocs()), len(r.doneNow())
	var late []string
	for _, a := range r.allocs() {
		switch {
		case r.batch && a.RanSuccessfully():
		case a.ServerTerminalStatus() || a.IsReplaced(byID[a.NextAllocation]):
		case a.ClientStatus == structs.AllocClientStatusUnknown:
			// Evaluations that are due within 5 seconds are made together
			at, eligible := a.NextRescheduleTimeByTime(a.LastUnknown())
			if eligible && time.Since(at) > batchedFailedAllocWindowSize && int(a.Index()) < count {
				late = append(late, a.Name)
			} else {
				places++
			}
		case !r.batch && a.ClientStatus == structs.AllocClientStatusComplete:
		default:
			places++
		}
	}
	if len(late) > 0 && places < count {
		r.fail("late", "%v away, and %d of %d places are taken:%s", late, places, count, r.show())
	}
}

// end waits until no evaluation is left. Then one that nobody makes finds nothing to do,
// each allocation that failed has its replacement, and the count is there.
func (r *modelRun) end() {
	if d := r.deployment(); d != nil && d.Status == structs.DeploymentStatusPaused {
		r.setDeployment(structs.DeploymentStatusRunning)
		r.process()
	}
	r.logf("END")
	for n := 0; len(r.delayed) > 0 && r.failed == ""; n++ {
		if n == 60 {
			r.fail("never-quiet", "%d evaluations still wait:%s", len(r.delayed), r.show())
			return
		}
		r.pass(time.Hour)
	}
	for range 12 {
		r.healthy(100)
		r.promote()
		r.process()
		r.pass(time.Hour)
	}
	if r.failed != "" {
		return
	}
	r.check()

	job, d := r.job(), r.deployment()
	failedDeployment := d != nil && d.Status == structs.DeploymentStatusFailed
	byID := allocsByID(r.allocs())
	for _, a := range r.allocs() {
		if a.ClientStatus != structs.AllocClientStatusFailed || a.ServerTerminalStatus() || a.IsReplaced(byID[a.NextAllocation]) ||
			failedDeployment && a.DeploymentID == d.ID || a.Job.Version != job.Version {
			continue
		}
		if _, eligible := a.NextRescheduleTime(); !eligible {
			continue
		}
		r.fail("forgotten", "%s failed and nothing reschedules it:%s", a.Name, r.show())
		return
	}
	if d != nil && d.Active() {
		r.fail("deployment-hangs", "%s", r.show())
		return
	}
	if r.batch {
		r.checkMissing()
	}
	r.logf("one more evaluation")
	if r.run(&structs.Evaluation{ID: uuid.Generate(), Namespace: "default", Priority: 50, Type: job.Type, JobID: "job",
		TriggeredBy: structs.EvalTriggerNodeUpdate, Status: structs.EvalStatusPending}) {
		r.fail("nobody-came", "an evaluation that no server makes still changes something:%s", r.show())
	}
}

func newModelRun(t *testing.T, kind string, seed int64) *modelRun {
	r := &modelRun{t: t, h: NewHarness(t), rng: rand.New(rand.NewSource(seed)), kind: kind, batch: kind == "batch", done: map[string]time.Time{}}
	r.h.OptimizePlan(true)
	for range 8 {
		n := mock.Node()
		must.NoError(t, r.h.State.UpsertNode(structs.MsgTypeTestSetup, r.h.NextIndex(), n))
		r.nodes = append(r.nodes, n)
	}
	return r
}

func modelJob(count int, change ...func(*structs.TaskGroup)) *structs.Job {
	job := rvJob(count, change...)
	job.Namespace, job.Version = "default", 0
	group := job.TaskGroups[0]
	group.Networks, group.Tasks[0].Services, group.Services = nil, nil, nil
	group.Tasks[0].Resources.CPU, group.Tasks[0].Resources.MemoryMB = 10, 10
	return job
}

func (r *modelRun) register(job *structs.Job) {
	must.NoError(r.t, r.h.State.UpsertJob(structs.MsgTypeTestSetup, r.h.NextIndex(), nil, job))
	r.due(structs.EvalTriggerJobRegister)
}

func runModel(t *testing.T, kind string, seed int64) (r *modelRun) {
	synctest.Test(t, func(t *testing.T) {
		r = newModelRun(t, kind, seed)
		job := modelJob(1 + r.rng.Intn(4))
		group := job.TaskGroups[0]
		policies := []*structs.ReschedulePolicy{
			{Delay: 30 * time.Second, DelayFunction: "exponential", MaxDelay: time.Hour, Unlimited: true},
			{Delay: 5 * time.Second, DelayFunction: "constant", Unlimited: true},
			{Delay: 5 * time.Second, DelayFunction: "constant", Attempts: 2, Interval: 10 * time.Minute},
		}
		group.ReschedulePolicy = policies[r.rng.Intn(len(policies))]
		if r.batch {
			job.Type = structs.JobTypeBatch
		} else if kind == "deployment" {
			rvUpdate(1+r.rng.Intn(3), []int{0, 0, 1, 2}[r.rng.Intn(4)])(group)
		}
		switch r.rng.Intn(4) {
		case 0, 1:
			rvMaxDisconnect([]time.Duration{20 * time.Second, 2 * time.Minute, time.Hour}[r.rng.Intn(3)])(group)
		case 2:
			rvStopAfter(30 * time.Second)(group)
		}
		r.logf("%s: count %d, update %v, max_client_disconnect %v, stop_after %v, reschedule %+v", kind, group.Count,
			group.Update != nil, group.MaxClientDisconnect, group.StopAfterClientDisconnect, *group.ReschedulePolicy)
		r.register(job)
		r.process()
		for i := 0; i < 16 && r.failed == ""; i++ {
			time.Sleep(time.Second)
			at := len(r.steps)
			event := r.event()
			// Sometimes several things happen before an evaluation runs
			for range r.rng.Intn(3) {
				if more := r.event(); more != "" {
					event += " + " + more
				}
			}
			if event == "" {
				continue
			}
			r.steps = slices.Insert(r.steps, at, "* "+event)
			r.process()
			r.pass(0) // what the evaluations made for now
			r.check()
		}
		if r.failed == "" {
			r.end()
		}
		synctest.Wait()
	})
	return r
}

// TestReconciler_Model lets random things happen to a job and runs only the evaluations
// that the servers make: for the event, for a change that the deployment watcher sees, and
// the delayed ones when their time has come. All nodes have room. It checks that not more
// run than the count, that no work of a batch job that is known to be done is started again
// or gets lost, and that at the end nothing is left that an evaluation would do, but that no
// evaluation comes for.
func TestReconciler_Model(t *testing.T) {
	t.Setenv("NORCA_TEST_LOG_LEVEL", "OFF")
	number := func(name string, value int64) int64 {
		if s := os.Getenv(name); s != "" {
			var err error
			value, err = strconv.ParseInt(s, 10, 64)
			must.NoError(t, err)
		}
		return value
	}
	first, runs := number(modelSeed, 1), number(modelRuns, 100)
	for _, kind := range []string{"service", "deployment", "batch"} {
		if only := os.Getenv(modelKind); only != "" && only != kind {
			continue
		}
		t.Run(kind, func(t *testing.T) {
			seeds := map[string][]int64{}
			for seed := first; seed < first+runs; seed++ {
				r := runModel(t, kind, seed)
				if r.failed != "" {
					seeds[r.failed] = append(seeds[r.failed], seed)
					if len(seeds[r.failed]) <= 1 {
						t.Errorf("%s, %s, seed %d:\n%s", r.failed, kind, seed, strings.Join(r.steps, "\n"))
					}
				} else if os.Getenv(modelTrace) != "" {
					t.Logf("seed %d:\n%s", seed, strings.Join(r.steps, "\n"))
				}
			}
			t.Logf("SUMMARY %s: seeds %d to %d, failed %v", kind, first, first+runs-1, seeds)
		})
	}
}
