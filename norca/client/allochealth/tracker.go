// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allochealth

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/consul/api"
	"github.com/hashicorp/go-hclog"
	"golang.org/x/exp/maps"
)

const (
	// AllocHealthEventSource is the source used for emitting task events
	AllocHealthEventSource = "Alloc Unhealthy"

	// checkLookupInterval is the pace at which we check if the Consul or Nomad
	// checks for an allocation are healthy or unhealthy.
	checkLookupInterval = 500 * time.Millisecond

	// readyAnswerTime is how long a driver can take to say if a task is ready
	// before an event says that it does not answer. On a host under load an
	// answer can take seconds.
	readyAnswerTime = 10 * time.Second
)

// Tracker tracks the health of an allocation and makes health events watchable
// via channels.
type Tracker struct {
	// ctx and cancelFn is used to shutdown the tracker
	ctx      context.Context
	cancelFn context.CancelFunc

	// alloc is the alloc we are tracking
	alloc *structs.Allocation

	// tg is the task group we are tracking
	tg *structs.TaskGroup

	// minHealthyTime is the duration an alloc must remain healthy to be
	// considered healthy
	minHealthyTime time.Duration

	// checkLookupInterval is the repeated interval after which which we check
	// if the checks are healthy or unhealthy.
	checkLookupInterval time.Duration

	// useChecks specifies whether to consider Consul and Nomad service checks.
	useChecks bool

	// consulCheckCount is the total number of Consul service checks in the task
	// group including task level checks.
	consulCheckCount int

	// nomadChecks are the Nomad service checks of the task group including task
	// level checks, by the ID that their results have (Norca).
	nomadChecks map[structs.CheckID]expectedCheck

	// allocUpdates is a listener for retrieving new alloc updates
	allocUpdates *cstructs.AllocListener

	// consulClient is used to look up the status of Consul service checks
	consulClient serviceregistration.Handler

	// checkStore is used to lookup the status of Nomad service checks
	checkStore checkstore.Shim

	// healthy is used to signal whether we have determined the allocation to be
	// healthy or unhealthy
	healthy chan bool

	// allocStopped is triggered when the allocation is stopped and tracking is
	// not needed
	allocStopped chan struct{}

	// lifecycleTasks is a map of ephemeral tasks and their lifecycle hooks.
	// These tasks may terminate without affecting alloc health
	lifecycleTasks map[string]string

	// taskEnvs maps each task in the allocation to a *taskenv.TaskEnv that is
	// used to interpolate runtime variables used in service definitions.
	taskEnvs map[string]*taskenv.TaskEnv

	// readiness is what SetReadiness got
	readiness map[string]func() (bool, error)

	// consulServices are the interpolated Consul services of the group
	consulServices []*structs.Service

	// started has the start time of each task since tasksSince. Only run uses
	// it, and the fields below, up to lock.
	started map[string]time.Time

	// nextLook is when the checks are looked up again
	nextLook time.Time

	// lookupErrors counts the lookups of the Consul checks in a row that failed
	lookupErrors int

	// consulAnswers gets the answer to a lookup; asked is set until then
	consulAnswers chan consulAnswer
	asked         bool

	// nextAsk is when the tasks that are not ready are asked again, and
	// readyAnswers gets what they say (Norca)
	nextAsk      time.Time
	readyAnswers chan readyAnswer

	// lock is used to lock shared fields listed below
	lock sync.Mutex

	// tasksSince and checksSince are since when all tasks run and all checks
	// pass, zero when they do not (Norca). Healthy is an allocation for which
	// both are true for minHealthyTime. As these are moments and not timers, one
	// need not wait for the other, and nothing is armed again while it does.
	tasksSince  time.Time
	checksSince time.Time

	// processes are those of the tasks in readiness that run now (Norca)
	processes map[string]*process

	// allocFailed marks whether the allocation failed
	allocFailed bool

	// taskStates are the latest states of the tasks
	taskStates map[string]*structs.TaskState

	// registrations are what Consul said last of the allocation
	registrations *serviceregistration.AllocRegistration

	// logger is for logging things
	logger hclog.Logger
}

// expectedCheck is a check that has to pass before the allocation is healthy.
type expectedCheck struct {
	name, service string

	// tasks are those that get the event when it does not pass
	tasks []string
}

// process is one run of a task that says when it is ready. A new start of the task has a new
// one, so an answer that comes late says nothing about it (Norca).
type process struct {
	startedAt  time.Time
	askedAt    time.Time // zero if no answer is still to come
	readySince time.Time // zero until the first yes
	why        string    // it was not ready, by the last answer; it can be empty
}

type readyAnswer struct {
	of    *process
	ready bool
	err   error
}

// NewTracker returns a health tracker for the given allocation.
//
// Depending on job configuration, an allocation's health takes into consideration
// - An alloc listener
// - Consul checks (via consul API)
// - Nomad checks (via client state)
// - Tasks that say when they are ready (SetReadiness)
func NewTracker(
	parentCtx context.Context,
	logger hclog.Logger,
	alloc *structs.Allocation,
	allocUpdates *cstructs.AllocListener,
	taskEnvBuilder *taskenv.Builder,
	consulClient serviceregistration.Handler,
	checkStore checkstore.Shim,
	minHealthyTime time.Duration,
	useChecks bool,
) *Tracker {

	t := &Tracker{
		healthy:             make(chan bool, 1),
		allocStopped:        make(chan struct{}),
		alloc:               alloc,
		tg:                  alloc.Job.LookupTaskGroup(alloc.TaskGroup),
		minHealthyTime:      minHealthyTime,
		useChecks:           useChecks,
		allocUpdates:        allocUpdates,
		consulClient:        consulClient,
		checkStore:          checkStore,
		checkLookupInterval: checkLookupInterval,
		logger:              logger,
		lifecycleTasks:      map[string]string{},
		nomadChecks:         map[structs.CheckID]expectedCheck{},
		consulAnswers:       make(chan consulAnswer, 1),
		readyAnswers:        make(chan readyAnswer),
		processes:           map[string]*process{},
	}

	// Build the map of TaskEnv for each task. Create the group-level TaskEnv
	// first because taskEnvBuilder is mutated in every loop and we can't undo
	// a call to UpdateTask().
	t.taskEnvs = make(map[string]*taskenv.TaskEnv, len(t.tg.Tasks)+1)
	t.taskEnvs[""] = taskEnvBuilder.UpdateTask(alloc, nil).Build()
	t.expectChecks("", t.tg.Services)

	for _, task := range t.tg.Tasks {
		if task.Lifecycle != nil && !task.Lifecycle.Sidecar {
			t.lifecycleTasks[task.Name] = task.Lifecycle.Hook
		}

		t.taskEnvs[task.Name] = taskEnvBuilder.UpdateTask(alloc, task).Build()
		t.expectChecks(task.Name, task.Services)
	}

	// interpolate services to replace runtime variables
	for _, service := range t.tg.ConsulServices() {
		env := t.taskEnvs[service.TaskName]
		if env == nil {
			// This is not expected to happen, but guard against a nil
			// task environment that could case a panic.
			t.logger.Error("failed to interpolate service runtime variables: task environment not found",
				"alloc_id", t.alloc.ID, "task", service.TaskName)
			continue
		}
		t.consulServices = append(t.consulServices, taskenv.InterpolateService(env, service))
	}

	t.ctx, t.cancelFn = context.WithCancel(parentCtx)
	return t
}

// expectChecks adds the checks of the services of a task, or of the group when
// task is empty. Their IDs are those of the hook that runs the Nomad checks,
// which interpolates the services in the same way: a check without a result has
// not run yet, and does not count as passed (Norca).
func (t *Tracker) expectChecks(task string, services []*structs.Service) {
	c, _ := countChecks(services)
	t.consulCheckCount += c

	for _, service := range services {
		if service.Provider != structs.ServiceProviderNomad {
			continue
		}
		service = taskenv.InterpolateService(t.taskEnvs[task], service)
		for _, check := range service.Checks {
			if check.HasRole(structs.CheckRoleLiveness) {
				continue // does not count toward allocation health
			}
			id := structs.NomadCheckID(t.alloc.ID, t.alloc.TaskGroup, service, check)
			if _, exists := t.nomadChecks[id]; !exists { // the first of two runs
				t.nomadChecks[id] = expectedCheck{check.Name, service.Name, checks.TasksOf(t.tg, task, service, check)}
			}
		}
	}
}

func countChecks(services []*structs.Service) (consul, nomad int) {
	for _, service := range services {
		// liveness checks do not count toward allocation health
		n := countHealthChecks(service.Checks)
		switch service.Provider {
		case structs.ServiceProviderNomad:
			nomad += n
		default:
			consul += n
		}
	}
	return
}

// countHealthChecks returns the number of checks that count toward allocation
// health, that is all but liveness checks.
func countHealthChecks(checks []*structs.ServiceCheck) int {
	n := 0
	for _, check := range checks {
		if !check.HasRole(structs.CheckRoleLiveness) {
			n++
		}
	}
	return n
}

// SetReadiness sets the tasks that are not healthy only because they run, with the call that
// says if the present process of one is ready (Norca). An error says why it is not. The call
// is made on a goroutine of its own and can take its time. After the first yes a process
// counts as ready until it ends. It has to be called before Start.
func (t *Tracker) SetReadiness(readiness map[string]func() (bool, error)) {
	t.readiness = readiness
}

// Start starts the watcher.
func (t *Tracker) Start() {
	go t.run()
}

// HealthyCh returns a channel that will emit a boolean indicating the health of
// the allocation.
func (t *Tracker) HealthyCh() <-chan bool {
	return t.healthy
}

// AllocStoppedCh returns a channel that will be fired if the allocation is
// stopped. This means that health will not be set.
func (t *Tracker) AllocStoppedCh() <-chan struct{} {
	return t.allocStopped
}

// TaskEvents returns a map of events by task. This should only be called after
// health has been determined. Only tasks that have contributed to the
// allocation being unhealthy will have an event. deadline is the time by which
// the allocation had to be healthy.
func (t *Tracker) TaskEvents(deadline time.Time) map[string]*structs.TaskEvent {
	t.lock.Lock()
	defer t.lock.Unlock()

	// Nothing to do since the failure wasn't task related
	if t.allocFailed {
		return nil
	}

	var failing map[string][]string
	if t.useChecks {
		failing = t.failingChecks()
	}

	// Go through are task information and build the event map
	events := make(map[string]*structs.TaskEvent, len(t.tg.Tasks))
	for _, task := range t.tg.Tasks {
		message, ok := taskEvent(task, t.taskStates[task.Name], deadline, t.tg.Update.HealthyDeadline, t.tg.Update.MinHealthyTime)
		if p := t.processes[task.Name]; !ok && p != nil {
			message, ok = p.event(time.Now(), deadline, t.tg.Update.HealthyDeadline, t.tg.Update.MinHealthyTime)
		}
		if texts := failing[task.Name]; !ok && len(texts) > 0 {
			message, ok = fmt.Sprintf("Checks not passing by healthy_deadline of %v: %s", t.tg.Update.HealthyDeadline, strings.Join(texts, "; ")), true
		}
		if ok {
			events[task.Name] = structs.NewTaskEvent(AllocHealthEventSource).SetMessage(message)
		}
	}

	// All is well now, but not for long enough
	if len(events) == 0 && !t.tasksSince.IsZero() {
		for _, task := range t.tg.Tasks {
			if task.Lifecycle == nil {
				events[task.Name] = structs.NewTaskEvent(AllocHealthEventSource).SetMessage(fmt.Sprintf(
					"Tasks and checks not healthy for min_healthy_time of %v by healthy_deadline of %v",
					t.tg.Update.MinHealthyTime, t.tg.Update.HealthyDeadline))
			}
		}
	}

	return events
}

// decide tells the health of the allocation, and is the last act of the tracker.
func (t *Tracker) decide(healthy bool) {
	select {
	case t.healthy <- healthy:
		// nothing
	default:
	}
}

// run looks at the tasks with each update of the allocation, and at the checks
// each checkLookupInterval, until it can decide.
func (t *Tracker) run() {
	defer t.cancelFn()

	timer := time.NewTimer(0)
	defer timer.Stop()

	// a listener is optional
	var updates <-chan *structs.Allocation
	if t.allocUpdates != nil {
		updates = t.allocUpdates.Ch()
	}

	for alloc := t.alloc; ; {
		// If the alloc is being stopped by the server just exit
		switch alloc.DesiredStatus {
		case structs.AllocDesiredStatusStop, structs.AllocDesiredStatusEvict:
			t.logger.Trace("desired status is terminal for alloc", "alloc_id", alloc.ID, "desired_status", alloc.DesiredStatus)
			close(t.allocStopped)
			return
		}

		now := time.Now()
		if failed := t.lookAtTasks(alloc, now); failed {
			t.decide(false)
			return
		}
		if t.usesChecks() && !now.Before(t.nextLook) {
			t.nextLook = now.Add(t.checkLookupInterval)
			if t.consulCheckCount > 0 {
				t.askConsul()
			} else {
				t.setChecks(t.nomadChecksPass(), now)
			}
		}
		if !now.Before(t.nextAsk) && t.askReady(now) {
			t.nextAsk = now.Add(t.checkLookupInterval)
		}
		healthy, wait := t.look(now)
		if healthy {
			t.decide(true)
			return
		}
		timer.Reset(wait)

		select {
		case <-t.ctx.Done():
			return
		case newAlloc, ok := <-updates:
			if !ok {
				return
			}
			alloc = newAlloc
		case answer := <-t.consulAnswers:
			t.takeAnswer(answer, time.Now())
		case answer := <-t.readyAnswers:
			t.takeReady(answer, time.Now())
		case <-timer.C:
		}
	}
}

// longWait is for a tracker that has nothing to look at before the next update
// of the allocation.
const longWait = time.Hour

func (t *Tracker) usesChecks() bool {
	return t.useChecks && t.consulCheckCount+len(t.nomadChecks) > 0
}

// look returns whether the allocation is healthy, and otherwise how long there
// is nothing to do without an update of the allocation. That is never 0, also
// for a minHealthyTime of 0: what is missing then comes with an update of the
// allocation or with a look at the checks.
func (t *Tracker) look(now time.Time) (healthy bool, wait time.Duration) {
	t.lock.Lock()
	defer t.lock.Unlock()

	wait = longWait
	since := t.tasksSince
	for _, p := range t.processes {
		if p.readySince.IsZero() {
			since, wait = time.Time{}, t.nextAsk.Sub(now)
			break
		}
		if !since.IsZero() && p.readySince.After(since) {
			since = p.readySince
		}
	}
	if t.usesChecks() {
		wait = min(wait, t.nextLook.Sub(now))
		if since.IsZero() || t.checksSince.IsZero() || t.lookupErrors > 0 {
			return false, wait
		}
		if t.checksSince.After(since) {
			since = t.checksSince
		}
	}
	if since.IsZero() {
		return false, wait
	}
	left := t.minHealthyTime - now.Sub(since)
	return left <= 0, min(wait, left)
}

// lookAtTasks takes over the states of the tasks. It returns true if one says
// that the allocation cannot get healthy any more.
func (t *Tracker) lookAtTasks(alloc *structs.Allocation, now time.Time) (failed bool) {
	t.lock.Lock()
	defer t.lock.Unlock()

	t.taskStates = alloc.TaskStates

	running := true
	started := make(map[string]time.Time, len(t.tg.Tasks))
	for _, task := range t.tg.Tasks {
		state, hook := alloc.TaskStates[task.Name], t.lifecycleTasks[task.Name]
		t.lookAtProcess(task.Name, state)

		// If the task is a poststop task we do not want to evaluate it
		// since it will remain pending until the main task has finished
		// or exited.
		if hook == structs.TaskLifecycleHookPoststop {
			continue
		}
		if state == nil {
			running = false
			continue
		}

		// If this is a poststart task which has already succeeded, we
		// should skip evaluation.
		if hook == structs.TaskLifecycleHookPoststart && state.Successful() {
			continue
		}

		// One of the tasks has failed so we can exit watching
		if state.Failed || (!state.FinishedAt.IsZero() && hook != structs.TaskLifecycleHookPrestart) {
			return true
		}

		if state.State == structs.TaskStatePending {
			running = false
			continue
		}
		started[task.Name] = state.StartedAt // either running or exited successfully
	}

	// If the alloc is marked as failed by the client but none of the
	// individual tasks failed, that means something failed at the alloc
	// level.
	if alloc.ClientStatus == structs.AllocClientStatusFailed {
		t.allocFailed = true
		return true
	}

	switch {
	case !running:
		t.tasksSince, t.started = time.Time{}, nil
	case t.tasksSince.IsZero() || t.restarted(started):
		// The time begins again. What the checks said was of the processes
		// before.
		t.tasksSince, t.started = now, started
		t.checksSince, t.nextLook = time.Time{}, time.Time{}
	default:
		t.started = started
	}
	return false
}

// lookAtProcess notes that a task that says when it is ready runs, starts again
// or does not run. The lock is held.
func (t *Tracker) lookAtProcess(task string, state *structs.TaskState) {
	switch {
	case t.readiness[task] == nil:
	case state == nil || state.State != structs.TaskStateRunning:
		delete(t.processes, task)
	case t.processes[task] == nil || !t.processes[task].startedAt.Equal(state.StartedAt):
		t.processes[task] = &process{startedAt: state.StartedAt}
	}
}

// askReady asks each task that is not ready yet, unless its last answer is still
// to come. The driver may take its time, or hang: then the task is not ready, and
// the tracker goes on. It returns false if all are ready.
func (t *Tracker) askReady(now time.Time) bool {
	t.lock.Lock()
	defer t.lock.Unlock()
	waiting := false
	for task, p := range t.processes {
		if !p.readySince.IsZero() {
			continue
		}
		waiting = true
		if !p.askedAt.IsZero() {
			continue
		}
		p.askedAt = now
		ask := t.readiness[task]
		go func() {
			answer := readyAnswer{of: p}
			answer.ready, answer.err = ask()
			select {
			case t.readyAnswers <- answer:
			case <-t.ctx.Done():
			}
		}()
	}
	return waiting
}

func (t *Tracker) takeReady(answer readyAnswer, now time.Time) {
	t.lock.Lock()
	defer t.lock.Unlock()
	p := answer.of
	p.askedAt, p.why = time.Time{}, ""
	switch {
	case answer.err != nil:
		p.why = structs.TruncateCheckOutput(answer.err.Error())
	case answer.ready:
		p.readySince = now
	}
}

// event returns whether the process has kept the allocation from getting healthy
// by the deadline, and an event description of why.
func (p *process) event(now, deadline time.Time, healthyDeadline, minHealthyTime time.Duration) (string, bool) {
	if !p.readySince.IsZero() {
		return fmt.Sprintf("Task not ready for min_healthy_time of %v by healthy_deadline of %v", minHealthyTime, healthyDeadline),
			p.readySince.Add(minHealthyTime).After(deadline)
	}
	why := p.why
	if !p.askedAt.IsZero() && now.Sub(p.askedAt) >= readyAnswerTime {
		why = "its driver does not answer"
		if p.why != "" {
			why += ", and said before: " + p.why
		}
	}
	message := fmt.Sprintf("Task runs, but was not ready by healthy_deadline of %v", healthyDeadline)
	if why != "" {
		message += ": " + why
	}
	return message, true
}

// restarted returns whether a task has another start time than before. The
// times are not compared in order, as the clock may have been set back.
func (t *Tracker) restarted(started map[string]time.Time) bool {
	for task, at := range started {
		if before, ok := t.started[task]; !ok || !before.Equal(at) {
			return true
		}
	}
	return false
}

// maxLookupErrors is the number of failed lookups in a row after which the
// checks no longer count as passing. A single one only delays the decision to
// the next answer.
const maxLookupErrors = 3

// consulAnswer is the answer to one lookup of the Consul checks.
type consulAnswer struct {
	registrations *serviceregistration.AllocRegistration
	err           error

	// tasksSince is that of the time of the question
	tasksSince time.Time
}

// askConsul looks up the Consul checks, unless the answer to the last lookup is
// still to come. Consul may take its time: the tracker goes on without it, and
// sees when a task fails.
func (t *Tracker) askConsul() {
	if t.asked {
		return
	}
	t.asked = true
	answer := consulAnswer{tasksSince: t.tasksSince}
	go func() {
		answer.registrations, answer.err = t.consulClient.AllocRegistrations(t.alloc.ID)
		t.consulAnswers <- answer
	}()
}

func (t *Tracker) takeAnswer(answer consulAnswer, now time.Time) {
	t.asked = false
	if !answer.tasksSince.Equal(t.tasksSince) {
		t.nextLook = time.Time{} // it is of the processes before
		return
	}
	if answer.err != nil {
		t.lookupErrors++
		switch t.lookupErrors {
		case 1:
			t.logger.Warn("error looking up Consul registrations for allocation", "error", answer.err, "alloc_id", t.alloc.ID)
		case maxLookupErrors:
			t.setChecks(false, now)
		}
		return
	}
	t.lookupErrors = 0
	t.lock.Lock()
	t.registrations = answer.registrations
	t.lock.Unlock()
	t.setChecks(answer.registrations != nil && evaluateConsulChecks(t.consulServices, answer.registrations), now)
}

// setChecks notes whether all checks pass.
func (t *Tracker) setChecks(passing bool, now time.Time) {
	t.lock.Lock()
	defer t.lock.Unlock()
	switch {
	case !passing:
		t.checksSince = time.Time{}
	case t.checksSince.IsZero():
		t.checksSince = now
	}
}

// nomadChecksPass returns whether each Nomad check has passed the last time it
// ran.
func (t *Tracker) nomadChecksPass() bool {
	results := t.checkStore.List(t.alloc.ID)
	for id := range t.nomadChecks {
		if !nomadCheckPasses(results[id]) {
			return false
		}
	}
	return true
}

func nomadCheckPasses(result *structs.CheckQueryResult) bool {
	switch {
	case result == nil:
		return false
	case result.Status == structs.CheckFailure:
		return result.Mode == structs.Readiness // its failures are to be ignored
	default:
		return result.Status == structs.CheckSuccess
	}
}

// failingChecks says of each check that does not pass which one it is and why,
// by the tasks that it belongs to. The lock is held.
func (t *Tracker) failingChecks() map[string][]string {
	failing := make(map[string][]string)
	add := func(tasks []string, name, service, why string) {
		text := fmt.Sprintf("check %q of service %q %s", name, service, why)
		for _, task := range tasks {
			failing[task] = append(failing[task], text)
		}
	}

	if len(t.nomadChecks) > 0 {
		results := t.checkStore.List(t.alloc.ID)
		for id, check := range t.nomadChecks {
			result := results[id]
			switch {
			case nomadCheckPasses(result):
			case result == nil || result.Status == structs.CheckPending:
				add(check.tasks, check.name, check.service, "has no result yet")
			default:
				add(check.tasks, check.name, check.service, "failed: "+structs.TruncateCheckOutput(result.Output))
			}
		}
	}

	// what is registered is taken off
	missing := make(map[string]int)
	if t.registrations != nil && t.consulCheckCount > 0 {
		for workload, registered := range t.registrations.Tasks {
			tasks := []string{workload}
			if t.tg.LookupTask(workload) == nil {
				tasks = checks.MainTasks(t.tg)
			}
			for id, service := range registered.Services {
				name := id
				if service.Service != nil {
					name = service.Service.Service
				}
				for _, check := range service.Checks {
					missing[check.Name]--
					if !consulCheckPasses(check, service.CheckOnUpdate[check.CheckID]) {
						add(tasks, check.Name, name, "is "+check.Status+": "+structs.TruncateCheckOutput(check.Output))
					}
				}
				for _, check := range service.SidecarChecks {
					if !consulCheckPasses(check, "") {
						add(tasks, check.Name, name+" (sidecar)", "is "+check.Status+": "+structs.TruncateCheckOutput(check.Output))
					}
				}
			}
		}
	}
	for _, service := range t.consulServices {
		for _, check := range service.Checks {
			if check.HasRole(structs.CheckRoleLiveness) {
				continue
			}
			if missing[check.Name]++; missing[check.Name] > 0 {
				add(checks.TasksOf(t.tg, service.TaskName, service, check), check.Name, service.Name, "is not registered in Consul")
			}
		}
	}

	for _, texts := range failing {
		slices.Sort(texts)
	}
	return failing
}

// consulCheckPasses returns whether a check in Consul keeps the allocation
// from getting healthy, by the on_update setting of its service.
func consulCheckPasses(check *api.AgentCheck, onUpdate string) bool {
	switch check.Status {
	case api.HealthWarning:
		return onUpdate == structs.OnUpdateIgnoreWarn || onUpdate == structs.OnUpdateIgnore
	case api.HealthCritical:
		return onUpdate == structs.OnUpdateIgnore
	default:
		return true
	}
}

func evaluateConsulChecks(services []*structs.Service, registrations *serviceregistration.AllocRegistration) bool {
	// First, identify any case where a check definition is missing or outdated
	// on the Consul side. Note that because check names are not unique, we must
	// also keep track of the counts on each side and make sure those also match.
	expChecks := make(map[string]int)
	regChecks := make(map[string]int)
	for _, service := range services {
		for _, check := range service.Checks {
			// liveness checks are executed by the client, not registered
			// in Consul
			if check.HasRole(structs.CheckRoleLiveness) {
				continue
			}
			expChecks[check.Name]++
		}
	}
	for _, task := range registrations.Tasks {
		for _, service := range task.Services {
			for _, check := range service.Checks {
				regChecks[check.Name]++
			}
		}
	}

	// The sidecar service and checks are created when the service is
	// registered, not on job registration, so they won't appear in the jobspec.
	if !maps.Equal(expChecks, regChecks) {
		return false
	}

	// Now we can simply scan the status of each Check reported by Consul.
	for _, task := range registrations.Tasks {
		for _, service := range task.Services {
			for _, check := range service.Checks {
				if !consulCheckPasses(check, service.CheckOnUpdate[check.CheckID]) {
					return false
				}
			}

			// Check the health of Connect sidecars, so we don't accidentally
			// mark an allocation healthy before min_healthy_time. These don't
			// currently support on_update.
			if service.SidecarService != nil {
				for _, check := range service.SidecarChecks {
					if !consulCheckPasses(check, "") {
						return false
					}
				}
			}

		}
	}

	// All checks are present and healthy.
	return true
}

// taskEvent returns whether the task itself has kept the allocation from
// getting healthy by the deadline, and an event description of why.
func taskEvent(task *structs.Task, state *structs.TaskState, deadline time.Time, healthyDeadline, minHealthyTime time.Duration) (string, bool) {
	if state == nil {
		return "", false
	}
	if state.Failed {
		return "Unhealthy because of failed task", true
	}
	once := task.Lifecycle != nil && !task.Lifecycle.Sidecar

	switch state.State {
	case structs.TaskStatePending:
		if once && task.Lifecycle.Hook == structs.TaskLifecycleHookPoststop {
			return "", false // it waits for the end of the others
		}
		return fmt.Sprintf("Task not running by healthy_deadline of %v", healthyDeadline), true
	case structs.TaskStateDead:
		// non-sidecar hook lifecycle tasks are healthy if they exit with success
		if !once {
			return "Unhealthy because of dead task", true
		}
	case structs.TaskStateRunning:
		// We are running so check if we have been running long enough
		if state.StartedAt.Add(minHealthyTime).After(deadline) {
			return fmt.Sprintf("Task not running for min_healthy_time of %v by healthy_deadline of %v", minHealthyTime, healthyDeadline), true
		}
	}
	return "", false
}
