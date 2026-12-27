// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-set"
)

const (
	// checksHookName is the name of this hook as appears in logs
	checksHookName = "checks_hook"
)

// observers maintains a map from check_id -> observer for a particular check. Each
// observer in the map must share the same context.
type observers map[structs.CheckID]*observer

// An observer is used to execute a particular check on its interval and update the
// check store with those results.
type observer struct {
	ctx        context.Context
	cancel     context.CancelFunc
	checker    checks.Checker
	checkStore checkstore.Shim

	qc      *checks.QueryContext
	check   *structs.ServiceCheck
	allocID string

	// gate is the startup gate of the workload of the check, nil if the
	// workload has no startup check.
	gate *startupGate

	// thresholds applies success_before_passing and failures_before_critical,
	// nil if the check sets neither.
	thresholds *checkThresholds

	// tasks are those that the check belongs to (Norca, see checks.TasksOf)
	tasks []string

	// known is the last result that this observer has seen in the store. When
	// the store has another one, the check begins again. Only start uses it.
	known *structs.CheckQueryResult
}

// start checking our check on its interval
func (o *observer) start() {
	// compromise between immediate (too early) and waiting full interval (slow)
	firstWait := o.check.Interval / 2

	timer, cancel := helper.NewSafeTimer(firstWait)
	defer cancel()

	for {
		select {

		// exit the observer
		case <-o.ctx.Done():
			return

		// time to execute the check
		case <-timer.C:
			before := o.checkStore.Get(o.allocID, o.qc.ID)
			if before != nil && before != o.known {
				o.begin(before)
			}

			// startup check of the workload has not passed yet
			if o.waitForStartup() {
				timer.Reset(o.check.Interval)
				continue
			}

			query := checks.GetCheckQuery(o.check)
			result := o.checker.Do(o.ctx, o.qc, query)
			if o.ctx.Err() != nil {
				// the check was interrupted, which says nothing about the
				// service
				return
			}
			result.Role = o.check.Role
			o.thresholds.apply(result)

			// and put the results into the store, unless the process that was
			// asked is not the one that runs now
			if o.checkStore.Replace(o.allocID, before, result) {
				o.known = result
				o.observed(result)
			}

			// setup timer for next interval
			timer.Reset(o.check.Interval)
		}
	}
}

// begin takes over a result that is not of this observer: from before a restart
// of the client, or the pending one of a restarted task (Norca).
func (o *observer) begin(result *structs.CheckQueryResult) {
	o.known = result
	o.thresholds.begin(result.Status)
	if o.gate != nil && o.check.HasRole(structs.CheckRoleStartup) && result.Status == structs.CheckPending {
		o.gate.close()
	}
}

// stop checking our check - this will also interrupt an in-progress execution
func (o *observer) stop() {
	o.cancel()
}

// observes returns whether o runs check of service with the settings they have
// now. The ID of a check does not have all of them.
func (o *observer) observes(service *structs.Service, check *structs.ServiceCheck) bool {
	return o.check.Equal(check) &&
		o.qc.CustomAddress == service.Address &&
		o.qc.ServiceAddressFamily == service.AddressFamily
}

// checksHook manages checks of Nomad service registrations, at both the group and
// task level, by storing / removing them from the Client state store.
//
// Does not manage Consul service checks; see groupServiceHook instead.
type checksHook struct {
	logger  hclog.Logger
	network structs.NetworkStatus
	shim    checkstore.Shim
	checker checks.Checker
	allocID string

	// newEnvBuilder returns a builder of the group's environment; the
	// services are interpolated with the environment of their workload
	// (Norca, workloadEnv).
	newEnvBuilder func() *taskenv.Builder

	// fields that get re-initialized on allocation update
	lock      sync.RWMutex
	ctx       context.Context
	stop      func()
	observers observers
	alloc     *structs.Allocation

	// gates holds the startup gate of each workload with a startup check
	gates map[string]*startupGate
}

func newChecksHook(
	logger hclog.Logger,
	alloc *structs.Allocation,
	shim checkstore.Shim,
	network structs.NetworkStatus,
	newEnvBuilder func() *taskenv.Builder,
) *checksHook {
	h := &checksHook{
		logger:        logger.Named(checksHookName),
		allocID:       alloc.ID,
		alloc:         alloc,
		shim:          shim,
		network:       network,
		checker:       checks.New(logger),
		newEnvBuilder: newEnvBuilder,
	}
	h.initialize(alloc)
	return h
}

// initialize the dynamic fields of checksHook, which is to say setup all the
// observers and query context things associated with the alloc.
//
// Should be called during initial setup only.
func (h *checksHook) initialize(alloc *structs.Allocation) {
	h.lock.Lock()
	defer h.lock.Unlock()

	tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil {
		return
	}

	// fresh context and stop function for this allocation
	h.ctx, h.stop = context.WithCancel(context.Background())

	// fresh set of observers
	h.observers = make(observers)
	h.gates = make(map[string]*startupGate)

	// set the initial alloc
	h.alloc = alloc
}

// observe will create the observer for each service in services.
// services must contain only checks executed by the client (see
// clientCheckedServices).
//
// Caller must hold h.lock.
func (h *checksHook) observe(alloc *structs.Allocation, services []checkedService) {
	var ports structs.AllocatedPorts
	var networks structs.Networks
	if alloc.AllocatedResources != nil {
		ports = alloc.AllocatedResources.Shared.Ports
		networks = alloc.AllocatedResources.Shared.Networks
	}

	// a kill came first, and has purged the results
	if h.ctx.Err() != nil {
		return
	}

	group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	hostNetwork := group != nil && group.HasHostNetwork()

	gates := startupGates(alloc, services, h.gates)
	seen := set.New[structs.CheckID](len(h.observers))

	for _, cs := range services {
		service := cs.service
		for _, check := range service.Checks {

			// remember the initialization time
			now := time.Now().UTC().Unix()

			// create the deterministic check id for this check
			id := structs.NomadCheckID(alloc.ID, alloc.TaskGroup, service, check)

			// of two checks with one ID, the first is observed
			if !seen.Insert(id) {
				continue
			}

			// an observer for this check already exists; it is replaced when
			// the check was changed in place
			if o, exists := h.observers[id]; exists {
				if o.observes(service, check) {
					continue
				}
				o.stop()
			}

			ctx, cancel := context.WithCancel(h.ctx)

			// create the observer for this check
			h.observers[id] = &observer{
				ctx:        ctx,
				cancel:     cancel,
				check:      check.Copy(),
				checkStore: h.shim,
				checker:    h.checker,
				allocID:    h.allocID,
				qc: &checks.QueryContext{
					ID:                   id,
					CustomAddress:        service.Address,
					ServicePortLabel:     service.PortLabel,
					HostNetwork:          hostNetwork,
					ServiceAddressFamily: service.AddressFamily,
					Ports:                ports,
					Networks:             networks,
					NetworkStatus:        h.network,
					Group:                alloc.Name,
					Task:                 service.TaskName,
					Service:              service.Name,
					Check:                check.Name,
				},
				gate:       gates[cs.workload],
				thresholds: newCheckThresholds(check),
				tasks:      checks.TasksOf(alloc.Job.LookupTaskGroup(alloc.TaskGroup), cs.task(), service, check),
			}

			// insert a pending result into state store for each check; the
			// store keeps the result it has of a check that was changed
			result := checks.Stub(id, structs.GetCheckMode(check), now, alloc.Name, service.TaskName, service.Name, check.Name)
			result.Role = check.Role
			_ = h.shim.Set(h.allocID, result) // logged; the check runs without it on the disk too

			// start the observer
			go h.observers[id].start()
		}
	}
}

// workloadEnvs returns the environment of each workload of alloc, built on
// first use (Norca): the group's for group services, the task's for task
// services, as the hooks that register the services interpolate them.
func (h *checksHook) workloadEnvs(alloc *structs.Allocation) func(workload string) *taskenv.TaskEnv {
	envs := make(map[string]*taskenv.TaskEnv)
	return func(workload string) *taskenv.TaskEnv {
		if env, ok := envs[workload]; ok {
			return env
		}
		var task *structs.Task
		if workload != groupWorkload {
			task = alloc.LookupTask(workload)
		}
		env := h.newEnvBuilder().UpdateTask(alloc, task).Build()
		envs[workload] = env
		return env
	}
}

func (h *checksHook) Name() string {
	return checksHookName
}

func (h *checksHook) Prerun() error {
	h.lock.Lock()
	defer h.lock.Unlock()

	group := h.alloc.Job.LookupTaskGroup(h.alloc.TaskGroup)
	if group == nil {
		return nil
	}

	interpolatedServices := interpolateCheckedServices(h.workloadEnvs(h.alloc), clientCheckedServices(group))

	// an update that removed checks may have been the last act of the client
	// before this one
	h.removeOthers(h.alloc, interpolatedServices)

	// create and start observers of nomad service checks in alloc, and of
	// the liveness checks of consul services
	h.observe(h.alloc, interpolatedServices)

	return nil
}

func (h *checksHook) Update(request *interfaces.RunnerUpdateRequest) error {
	h.lock.Lock()
	defer h.lock.Unlock()

	group := request.Alloc.Job.LookupTaskGroup(request.Alloc.TaskGroup)
	if group == nil {
		return nil
	}

	// get all group and task level services using nomad provider, and the
	// liveness checks of those using consul, interpolated as in Prerun
	// (Norca): the IDs of their checks depend on the interpolated values
	services := interpolateCheckedServices(h.workloadEnvs(request.Alloc), clientCheckedServices(group))

	h.removeOthers(request.Alloc, services)

	// remember this new alloc
	h.alloc = request.Alloc

	// ensure we are observing new and changed checks (idempotent)
	h.observe(request.Alloc, services)

	return nil
}

// removeOthers ends the checks that are not of services, and removes their
// results. Caller must hold h.lock.
func (h *checksHook) removeOthers(alloc *structs.Allocation, services []checkedService) {
	// create a set of the updated set of checks
	next := make([]structs.CheckID, 0, len(h.observers))
	for _, cs := range services {
		for _, check := range cs.service.Checks {
			next = append(next, structs.NomadCheckID(
				alloc.ID,
				alloc.TaskGroup,
				cs.service,
				check,
			))
		}
	}

	// stop the observers of the checks we are removing
	remove := h.shim.Difference(alloc.ID, next)
	if len(remove) == 0 {
		return
	}
	for _, id := range remove {
		// a result restored from the disk may have no observer
		if o, exists := h.observers[id]; exists {
			o.stop()
			delete(h.observers, id)
		}
	}

	// remove checks that are no longer part of the allocation; the next start
	// of the client removes what stays on the disk
	if err := h.shim.Remove(alloc.ID, remove); err != nil {
		h.logger.Error("failed to remove check results", "alloc_id", h.allocID, "error", err)
	}
}

// taskStarts resets the results of the checks of a task whose process is about
// to start (Norca). What a process before it has answered says nothing about
// the new one, which has to pass by itself: after a restart of the task, and
// after one of the machine. The tracker of the health, the catalog and the
// observers all go by the store.
func (h *checksHook) taskStarts(task string) {
	h.lock.Lock()
	defer h.lock.Unlock()

	var ids []structs.CheckID
	for id, o := range h.observers {
		if slices.Contains(o.tasks, task) {
			ids = append(ids, id)
		}
	}
	if err := h.shim.Reset(h.allocID, ids); err != nil {
		h.logger.Warn("failed to save that the checks of a task begin again", "alloc_id", h.allocID, "task", task, "error", err)
	}
}

// Shutdown stops the checks when the client ends (Norca). Their results stay
// for the next start.
func (h *checksHook) Shutdown() {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.stop()
}

func (h *checksHook) PreKill() {
	h.lock.Lock()
	defer h.lock.Unlock()

	// terminate our hook context, which threads down to all observers
	h.stop()

	// purge all checks for this allocation from the client state store
	if err := h.shim.Purge(h.allocID); err != nil {
		h.logger.Error("failed to purge check results", "alloc_id", h.allocID, "error", err)
	}
}
