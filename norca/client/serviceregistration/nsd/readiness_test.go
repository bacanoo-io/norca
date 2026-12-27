// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package nsd

import (
	"errors"
	"sort"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
	"github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func roleWorkload() *serviceregistration.WorkloadServices {
	check := func(name, role string) *structs.ServiceCheck {
		return &structs.ServiceCheck{
			Name:     name,
			Type:     "http",
			Path:     "/" + name,
			Interval: 5 * time.Second,
			Timeout:  time.Second,
			Role:     role,
		}
	}

	w := mockWorkload()
	w.Services = []*structs.Service{
		{
			Name:      "web",
			PortLabel: "http",
			Checks: []*structs.ServiceCheck{
				check("started", structs.CheckRoleStartup),
				check("alive", structs.CheckRoleLiveness),
			},
		},
		{
			Name:      "api",
			PortLabel: "http",
			Checks:    []*structs.ServiceCheck{check("ready", structs.CheckRoleReadiness)},
		},
		{
			Name:      "plain",
			PortLabel: "db",
		},
	}
	return w
}

// readinessHarness drives a registry against a real check store.
type readinessHarness struct {
	t        *testing.T
	shim     checkstore.Shim
	registry *registry
	workload *serviceregistration.WorkloadServices
	upserts  [][]*structs.ServiceRegistration
	fail     bool
}

func newReadinessHarness(t *testing.T, w *serviceregistration.WorkloadServices) *readinessHarness {
	logger := testlog.HCLogger(t)
	h := &readinessHarness{
		t:        t,
		shim:     checkstore.NewStore(logger, state.NewMemDB(logger)),
		workload: w,
	}
	h.registry = newRegistry(logger, h.shim, func(regs []*structs.ServiceRegistration) error {
		if h.fail {
			return errors.New("rpc failed")
		}
		h.upserts = append(h.upserts, regs)
		return nil
	}, func(string, string) error { return nil })
	h.registry.resendAt = time.Now().Add(time.Hour)
	return h
}

// set records the status of the check of the given name.
func (h *readinessHarness) set(name string, status structs.CheckStatus) {
	for _, service := range h.workload.Services {
		for _, check := range service.Checks {
			if check.Name == name {
				id := structs.NomadCheckID(h.workload.AllocInfo.AllocID, h.workload.AllocInfo.Group, service, check)
				must.NoError(h.t, h.shim.Set(h.workload.AllocInfo.AllocID, &structs.CheckQueryResult{
					ID:        id,
					Status:    status,
					Timestamp: time.Now().Unix(),
				}))
				return
			}
		}
	}
	h.t.Fatalf("no check %q", name)
}

// register registers the workload, and returns the registrations as sent.
func (h *readinessHarness) register() []*structs.ServiceRegistration {
	wanted := make([]wantedService, len(h.workload.Services))
	for i, service := range h.workload.Services {
		wanted[i] = wantedService{
			reg: &structs.ServiceRegistration{
				ID:          serviceregistration.MakeAllocServiceID(h.workload.AllocInfo.AllocID, h.workload.Name(), service),
				ServiceName: service.Name,
			},
			health: newReadyEntry(h.workload, service),
		}
	}
	must.NoError(h.t, h.registry.update(wanted, nil))
	return h.upserts[len(h.upserts)-1]
}

// update runs one pass of the loop and returns the names and Ready state of the
// registrations it sent.
func (h *readinessHarness) update() map[string]bool {
	before := len(h.upserts)
	h.registry.sync(time.Now())
	if len(h.upserts) == before {
		return nil
	}
	return readyByName(h.upserts[len(h.upserts)-1])
}

func readyByName(regs []*structs.ServiceRegistration) map[string]bool {
	result := make(map[string]bool, len(regs))
	for _, reg := range regs {
		result[reg.ServiceName] = reg.Ready
	}
	return result
}

func TestReadiness_Lifecycle(t *testing.T) {
	ci.Parallel(t)

	h := newReadinessHarness(t, roleWorkload())
	h.set("started", structs.CheckPending)
	h.set("alive", structs.CheckFailure)
	h.set("ready", structs.CheckPending)

	// the startup check gates every service of the workload
	regs := h.register()
	must.Eq(t, map[string]bool{"web": false, "api": false, "plain": false}, readyByName(regs))
	must.Nil(t, h.update())

	// startup passes: the services without readiness checks become ready,
	// whatever the liveness check says
	h.set("started", structs.CheckSuccess)
	must.Eq(t, map[string]bool{"web": true, "plain": true}, h.update())
	must.Nil(t, h.update())

	// readiness passes
	h.set("ready", structs.CheckSuccess)
	must.Eq(t, map[string]bool{"api": true}, h.update())

	// a startup failure after startup completed changes nothing
	h.set("started", structs.CheckFailure)
	must.Nil(t, h.update())

	// a readiness failure only affects its own service
	h.set("ready", structs.CheckFailure)
	must.Eq(t, map[string]bool{"api": false}, h.update())

	// once removed, the registrations are no longer updated
	for _, reg := range regs {
		must.NoError(t, h.registry.update(nil, []droppedService{{id: reg.ID}}))
	}
	must.MapEmpty(t, h.registry.entries)
	h.set("ready", structs.CheckSuccess)
	must.Nil(t, h.update())
}

// Two services with a check of the same name and settings: each has the health
// of its own check.
func TestReadiness_SameCheckOfTwoServices(t *testing.T) {
	ci.Parallel(t)

	w := mockWorkload()
	w.Services = nil
	for _, name := range []string{"api", "admin"} {
		w.Services = append(w.Services, &structs.Service{Name: name, PortLabel: name, Checks: []*structs.ServiceCheck{{
			Name: "alive", Type: "http", Path: "/health", Interval: 5 * time.Second, Timeout: time.Second,
		}}})
	}
	h := newReadinessHarness(t, w)
	e := make([]*readyEntry, len(w.Services))
	for i, service := range w.Services {
		e[i] = newReadyEntry(w, service)
		must.Len(t, 1, e[i].checks)
	}
	must.NoError(t, h.shim.Set(w.AllocInfo.AllocID, &structs.CheckQueryResult{ID: e[0].checks[0].id, Status: structs.CheckSuccess}))
	must.NoError(t, h.shim.Set(w.AllocInfo.AllocID, &structs.CheckQueryResult{ID: e[1].checks[0].id, Status: structs.CheckFailure}))

	regs := h.register()
	must.Eq(t, structs.ServiceHealthPassing, regs[0].Health)
	must.Eq(t, structs.ServiceHealthCritical, regs[1].Health)
}

func TestReadiness_NoRoleChecks(t *testing.T) {
	ci.Parallel(t)

	h := newReadinessHarness(t, mockWorkload())
	regs := h.register()

	// role-less checks do not affect Ready, but they make up the health
	for _, reg := range regs {
		must.True(t, reg.Ready)
	}
	must.Eq(t, structs.ServiceHealthPassing, regs[0].Health)
	must.Nil(t, regs[0].Checks)
	must.Eq(t, structs.ServiceHealthCritical, regs[1].Health)
	must.Eq(t, []*structs.ServiceRegistrationCheck{
		{Name: "check1", Status: structs.ServiceHealthCritical},
	}, regs[1].Checks)
}

func TestReadiness_Health(t *testing.T) {
	ci.Parallel(t)

	w := roleWorkload()
	w.Services[1].Checks = append(w.Services[1].Checks, &structs.ServiceCheck{
		Name:     "plain-check",
		Type:     "tcp",
		Interval: 5 * time.Second,
		Timeout:  time.Second,
	})

	h := newReadinessHarness(t, w)
	h.set("started", structs.CheckSuccess)
	h.set("ready", structs.CheckSuccess)
	h.set("plain-check", structs.CheckSuccess)

	regs := h.register()
	byName := func(regs []*structs.ServiceRegistration) map[string]*structs.ServiceRegistration {
		m := make(map[string]*structs.ServiceRegistration)
		for _, reg := range regs {
			m[reg.ServiceName] = reg
		}
		return m
	}
	api := byName(regs)["api"]
	must.True(t, api.Ready)
	must.Eq(t, structs.ServiceHealthPassing, api.Health)
	must.Len(t, 2, api.Checks)

	// a failing role-less check makes the instance critical, while it stays
	// ready
	h.set("plain-check", structs.CheckFailure)
	must.NoError(t, h.shim.Set(h.workload.AllocInfo.AllocID, &structs.CheckQueryResult{
		ID:     structs.NomadCheckID(h.workload.AllocInfo.AllocID, h.workload.AllocInfo.Group, w.Services[1], w.Services[1].Checks[1]),
		Status: structs.CheckFailure,
		Output: "connection refused",
	}))
	h.registry.sync(time.Now())
	sent := byName(h.upserts[len(h.upserts)-1])
	must.MapLen(t, 1, sent)
	must.True(t, sent["api"].Ready)
	must.Eq(t, structs.ServiceHealthCritical, sent["api"].Health)
	must.Eq(t, "connection refused", sent["api"].Checks[1].Output)

	// output changes alone are not sent
	must.NoError(t, h.shim.Set(h.workload.AllocInfo.AllocID, &structs.CheckQueryResult{
		ID:     structs.NomadCheckID(h.workload.AllocInfo.AllocID, h.workload.AllocInfo.Group, w.Services[1], w.Services[1].Checks[1]),
		Status: structs.CheckFailure,
		Output: "timeout",
	}))
	must.Nil(t, h.update())

	// an HTTP 429 is a warning
	must.NoError(t, h.shim.Set(h.workload.AllocInfo.AllocID, &structs.CheckQueryResult{
		ID:         structs.NomadCheckID(h.workload.AllocInfo.AllocID, h.workload.AllocInfo.Group, w.Services[1], w.Services[1].Checks[1]),
		Status:     structs.CheckFailure,
		StatusCode: 429,
	}))
	h.registry.sync(time.Now())
	sent = byName(h.upserts[len(h.upserts)-1])
	must.Eq(t, structs.ServiceHealthWarning, sent["api"].Health)
	must.True(t, sent["api"].Healthy())

	// the liveness check of "web" never counts toward its health
	must.Eq(t, structs.ServiceHealthPassing, byName(regs)["web"].Health)
	must.Nil(t, byName(regs)["web"].Checks)
}

func TestReadiness_Resend(t *testing.T) {
	ci.Parallel(t)

	h := newReadinessHarness(t, roleWorkload())
	h.register()
	now := time.Now()
	h.registry.resendAt = now.Add(healthResendInterval)

	must.Nil(t, h.update())
	// all registrations with checks are sent once in each interval
	h.registry.sync(now.Add(healthResendInterval))
	must.Len(t, 2, h.upserts)
	must.Len(t, 3, h.upserts[1])
	h.registry.sync(now.Add(healthResendInterval + time.Second))
	must.Len(t, 2, h.upserts)
}

func TestReadiness_StartupGatesHealth(t *testing.T) {
	ci.Parallel(t)

	h := newReadinessHarness(t, roleWorkload())
	regs := h.register()
	for _, reg := range regs {
		must.Eq(t, structs.ServiceHealthCritical, reg.Health)
		must.False(t, reg.Healthy())
	}

	h.set("started", structs.CheckSuccess)
	h.registry.sync(time.Now())
	for _, reg := range h.upserts[len(h.upserts)-1] {
		must.Eq(t, structs.ServiceHealthPassing, reg.Health, must.Sprint(reg.ServiceName))
	}
}

func TestReadiness_RestoredResults(t *testing.T) {
	ci.Parallel(t)

	// results restored after a client restart make the services ready at
	// registration time
	h := newReadinessHarness(t, roleWorkload())
	h.set("started", structs.CheckSuccess)
	h.set("ready", structs.CheckSuccess)

	regs := h.register()
	must.Eq(t, map[string]bool{"web": true, "api": true, "plain": true}, readyByName(regs))
}

func TestReadiness_KeepsStartupLatchOnUpdate(t *testing.T) {
	ci.Parallel(t)

	h := newReadinessHarness(t, roleWorkload())
	h.set("started", structs.CheckSuccess)
	h.register()

	// the running workload is updated while its startup check fails
	h.set("started", structs.CheckFailure)
	regs := h.register()
	must.True(t, readyByName(regs)["web"])
}

// The task of a group service starts again: the service stays registered, and is
// not ready until the startup check has passed for the new process.
func TestReadiness_StartupAgain(t *testing.T) {
	ci.Parallel(t)
	h := newReadinessHarness(t, roleWorkload())
	h.set("started", structs.CheckSuccess)
	h.set("ready", structs.CheckSuccess)
	must.True(t, readyByName(h.register())["api"])

	alloc := h.workload.AllocInfo
	service := h.workload.Services[0]
	id := structs.NomadCheckID(alloc.AllocID, alloc.Group, service, service.Checks[0])
	must.NoError(t, h.shim.Reset(alloc.AllocID, []structs.CheckID{id}))
	must.Eq(t, false, h.update()["api"])

	h.set("started", structs.CheckFailure)
	must.MapEmpty(t, h.update())
	h.set("started", structs.CheckSuccess)
	must.Eq(t, true, h.update()["api"])
	h.set("started", structs.CheckFailure)
	must.MapEmpty(t, h.update(), must.Sprint("a startup check that has passed does not count any more"))
}

// An update of a running workload changes its startup check: the service stays
// ready while the new check has no result yet.
func TestReadiness_UpdatedStartupCheck(t *testing.T) {
	ci.Parallel(t)
	h := newReadinessHarness(t, roleWorkload())
	h.set("started", structs.CheckSuccess)
	h.set("ready", structs.CheckSuccess)
	h.register()

	next := roleWorkload()
	next.AllocInfo = h.workload.AllocInfo
	next.Services[0].Checks[0].Path = "/changed"
	h.workload = next
	h.set("started", structs.CheckPending)
	must.True(t, readyByName(h.register())["api"])
}

// Results that the client could not read after its restart are missing: nothing
// that has a check begins as ready or healthy.
func TestReadiness_NoResults(t *testing.T) {
	ci.Parallel(t)
	w := roleWorkload()
	w.Services = append(w.Services, &structs.Service{Name: "norole", PortLabel: "http",
		Checks: []*structs.ServiceCheck{{Name: "norole", Type: "tcp", Interval: time.Second, Timeout: time.Second}}})
	h := newReadinessHarness(t, w)
	for _, reg := range h.register() {
		must.False(t, reg.Healthy(), must.Sprint(reg.ServiceName))
	}
}

func TestReadiness_UpdateRetries(t *testing.T) {
	ci.Parallel(t)

	h := newReadinessHarness(t, roleWorkload())
	h.register()

	h.set("started", structs.CheckSuccess)
	h.fail = true
	must.Nil(t, h.update())

	h.fail = false
	h.registry.sync(time.Now().Add(retryBase))
	must.Eq(t, map[string]bool{"web": true, "plain": true}, readyByName(h.upserts[len(h.upserts)-1]))
}

func TestServiceRegistrationHandler_Readiness(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, testHandlerReadiness)
}

func testHandlerReadiness(t *testing.T) {
	logger := testlog.HCLogger(t)
	shim := checkstore.NewStore(logger, state.NewMemDB(logger))

	var sent []*structs.ServiceRegistration
	rpc := func(method string, args, _ interface{}) error {
		if method == structs.ServiceRegistrationUpsertRPCMethod {
			sent = append(sent, args.(*structs.ServiceRegistrationUpsertRequest).Services...)
		}
		return nil
	}

	h := NewServiceRegistrationHandler(logger, &ServiceRegistrationHandlerCfg{
		Enabled:      true,
		CheckWatcher: new(mockCheckWatcher),
		CheckStore:   shim,
		RPCFn:        rpc,
	}).(*ServiceRegistrationHandler)
	defer h.Shutdown()

	w := roleWorkload()
	must.NoError(t, h.RegisterWorkload(w))
	must.Len(t, 3, sent)
	for _, reg := range sent {
		must.False(t, reg.Ready)
	}

	h.RemoveWorkload(w)
	must.MapEmpty(t, h.registry.entries)

	// services without role checks are registered as ready
	sent = nil
	must.NoError(t, h.RegisterWorkload(mockWorkload()))
	names := make([]string, 0, len(sent))
	for _, reg := range sent {
		must.True(t, reg.Ready)
		names = append(names, reg.ServiceName)
	}
	sort.Strings(names)
	must.Eq(t, []string{"redis-db", "redis-http"}, names)
}
