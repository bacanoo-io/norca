// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package nsd

import (
	"net/http"

	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// readyEntry computes the health of one registration: its Ready state, its
// aggregate Health and the states of the checks of its service.
//
// A registration is ready once the startup check of its workload (task or
// group) has passed, and while all the readiness checks of its service pass.
// Its Health is critical until the startup check has passed, and then the
// worst state of the readiness and role-less checks of its service. Liveness
// checks restart the task and do not count toward health. Registrations
// without checks have no entry: they are always ready and passing, which is how
// they behaved before check roles existed.
type readyEntry struct {
	allocID   string
	startup   structs.CheckID
	readiness []structs.CheckID

	// checks are the readiness and role-less checks of the service, which
	// make up its Health
	checks []healthCheck

	// started latches once the startup check has passed: it is the ID of that
	// check, empty until then. It is reset when the workload is removed, and
	// when the result of this check is pending again, as its task has a new
	// process. An update of a running workload keeps it, also when it changes
	// the check: the pending result is that of another check then (Norca).
	started structs.CheckID
}

// healthCheck is a check counting toward the health of a registration.
type healthCheck struct {
	id   structs.CheckID
	name string
	role string
}

// newReadyEntry returns the entry of the registration of service, which
// belongs to workload, or nil if the service has no checks to follow.
func newReadyEntry(workload *serviceregistration.WorkloadServices, service *structs.Service) *readyEntry {
	allocID := workload.AllocInfo.AllocID
	group := workload.AllocInfo.Group

	e := &readyEntry{allocID: allocID}

	// the startup check gates every service of the workload
	for _, s := range workload.Services {
		for _, check := range s.Checks {
			if check.HasRole(structs.CheckRoleStartup) {
				e.startup = structs.NomadCheckID(allocID, group, s, check)
			}
		}
	}

	for _, check := range service.Checks {
		id := structs.NomadCheckID(allocID, group, service, check)
		switch check.Role {
		case structs.CheckRoleReadiness:
			e.readiness = append(e.readiness, id)
		case "":
		default:
			continue
		}
		e.checks = append(e.checks, healthCheck{id: id, name: check.Name, role: check.Role})
	}

	if e.startup == "" && len(e.checks) == 0 {
		return nil
	}
	return e
}

// checkStatus maps the result of a Nomad check to the state of a catalog
// check. Checks that have not run yet are critical, as in Consul; an HTTP
// check answered with 429 Too Many Requests is a warning, as in Consul.
func checkStatus(result *structs.CheckQueryResult) string {
	if result == nil {
		return structs.ServiceHealthCritical
	}
	switch result.Status {
	case structs.CheckSuccess:
		return structs.ServiceHealthPassing
	case structs.CheckFailure:
		if result.StatusCode == http.StatusTooManyRequests {
			return structs.ServiceHealthWarning
		}
	}
	return structs.ServiceHealthCritical
}

// worse returns the worse of two health states.
func worse(a, b string) string {
	rank := func(s string) int {
		switch s {
		case structs.ServiceHealthPassing:
			return 0
		case structs.ServiceHealthWarning:
			return 1
		default:
			return 2
		}
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// apply computes the health of e from the check results of its allocation and
// sets it on reg.
func (e *readyEntry) apply(reg *structs.ServiceRegistration, results map[structs.CheckID]*structs.CheckQueryResult) {
	passing := func(id structs.CheckID) bool {
		result, exists := results[id]
		return exists && result.Status == structs.CheckSuccess
	}

	if result, exists := results[e.startup]; exists {
		switch {
		case result.Status == structs.CheckSuccess:
			e.started = e.startup
		case result.Status == structs.CheckPending && e.started == e.startup:
			e.started = ""
		}
	}
	started := e.startup == "" || e.started != ""

	ready := started
	for _, id := range e.readiness {
		if !passing(id) {
			ready = false
		}
	}

	health := structs.ServiceHealthPassing
	if !started {
		health = structs.ServiceHealthCritical
	}

	var checks []*structs.ServiceRegistrationCheck
	for _, c := range e.checks {
		result := results[c.id]
		status := checkStatus(result)
		health = worse(health, status)

		check := &structs.ServiceRegistrationCheck{Name: c.name, Role: c.role, Status: status}
		if result != nil {
			check.Output = structs.TruncateCheckOutput(result.Output)
		}
		checks = append(checks, check)
	}

	reg.Ready = ready
	reg.Health = health
	reg.Checks = checks
}
