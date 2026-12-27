// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package consul

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/consul/api"
	"github.com/shoenig/test/must"
)

// refusingAgent answers some requests with an error, as Consul does for a
// service that the token of the agent may not write.
type refusingAgent struct {
	*MockAgent
	refuse map[string]bool // IDs of services and checks
	err    error
}

func (a *refusingAgent) answer(id string) error {
	if a.refuse[id] {
		return a.err
	}
	return nil
}

func (a *refusingAgent) ServiceRegister(s *api.AgentServiceRegistration) error {
	if err := a.answer(s.ID); err != nil {
		return err
	}
	return a.MockAgent.ServiceRegister(s)
}

func (a *refusingAgent) ServiceDeregisterOpts(id string, q *api.QueryOptions) error {
	if err := a.answer(id); err != nil {
		return err
	}
	return a.MockAgent.ServiceDeregisterOpts(id, q)
}

func (a *refusingAgent) CheckRegister(c *api.AgentCheckRegistration) error {
	if err := a.answer(c.ID); err != nil {
		return err
	}
	return a.MockAgent.CheckRegister(c)
}

func (a *refusingAgent) CheckDeregisterOpts(id string, q *api.QueryOptions) error {
	if err := a.answer(id); err != nil {
		return err
	}
	return a.MockAgent.CheckDeregisterOpts(id, q)
}

func setupRefusing(t *testing.T) (*testFakeCtx, *refusingAgent) {
	ctx := setupFake(t)
	agent := &refusingAgent{
		MockAgent: ctx.FakeConsul,
		refuse:    make(map[string]bool),
		err:       api.StatusError{Code: http.StatusForbidden, Body: "Permission denied"},
	}
	ctx.ServiceClient.agentAPI = agent
	return ctx, agent
}

func serviceID(w *serviceregistration.WorkloadServices, i int) string {
	return serviceregistration.MakeAllocServiceID(w.AllocInfo.AllocID, w.Name(), w.Services[i])
}

func tcpCheck(name string) *structs.ServiceCheck {
	return &structs.ServiceCheck{
		Name: name, Type: structs.ServiceCheckTCP, PortLabel: "x", Interval: 10 * time.Second, Timeout: time.Second,
	}
}

// withChecks returns w with these checks at its first service.
func withChecks(w *serviceregistration.WorkloadServices, checks ...*structs.ServiceCheck) *serviceregistration.WorkloadServices {
	w = w.Copy()
	w.Services[0].Checks = checks
	return w
}

// What Consul refuses of one job does not keep the changes of the others out of
// Consul: one pass brings them all.
func TestServiceClient_Sync_RefusedByConsul(t *testing.T) {
	ci.Parallel(t)

	t.Run("services", func(t *testing.T) {
		ctx, agent := setupRefusing(t)
		refused := withChecks(testWorkload(), tcpCheck("refused"))
		agent.refuse[serviceID(refused, 0)] = true
		must.NoError(t, ctx.ServiceClient.RegisterWorkload(refused))
		ctx.ServiceClient.merge(<-ctx.ServiceClient.opCh)
		// in a map with this many entries the refused one is seldom the last
		for range 20 {
			must.NoError(t, ctx.ServiceClient.RegisterWorkload(testWorkload()))
			ctx.ServiceClient.merge(<-ctx.ServiceClient.opCh)
		}

		err := ctx.syncOnce(syncPeriodic)
		must.ErrorContains(t, err, "Permission denied")
		must.ErrorContains(t, err, refused.Services[0].Name)
		services, checks := ctx.registered()
		must.Len(t, 20, services)
		must.SliceEmpty(t, checks)

		// it is registered with its check once Consul takes it
		clear(agent.refuse)
		must.NoError(t, ctx.syncOnce(syncPeriodic))
		services, checks = ctx.registered()
		must.Len(t, 21, services)
		must.Len(t, 1, checks)
	})

	t.Run("checks", func(t *testing.T) {
		ctx, agent := setupRefusing(t)
		good, refused := withChecks(testWorkload(), tcpCheck("old")), testWorkload()
		must.NoError(t, ctx.ServiceClient.RegisterWorkload(good))
		must.NoError(t, ctx.syncOnce(syncNewOps))

		agent.refuse[serviceID(refused, 0)] = true
		must.NoError(t, ctx.ServiceClient.RegisterWorkload(refused))
		must.Error(t, ctx.syncOnce(syncNewOps))

		// the other job changes its check in place
		updated := withChecks(good, tcpCheck("new"))
		must.NoError(t, ctx.ServiceClient.UpdateWorkload(good, updated))
		must.Error(t, ctx.syncOnce(syncNewOps))
		_, checks := ctx.registered()
		must.Eq(t, []string{MakeCheckID(serviceID(updated, 0), updated.Services[0].Checks[0])}, checks)
	})

	t.Run("removals", func(t *testing.T) {
		ctx, agent := setupRefusing(t)
		refused := testWorkload()
		workloads := []*serviceregistration.WorkloadServices{refused}
		for range 20 {
			workloads = append(workloads, testWorkload())
		}
		for _, w := range workloads {
			must.NoError(t, ctx.ServiceClient.RegisterWorkload(w))
			must.NoError(t, ctx.syncOnce(syncNewOps))
		}
		agent.refuse[serviceID(refused, 0)] = true
		for _, w := range workloads {
			ctx.ServiceClient.RemoveWorkload(w)
			ctx.ServiceClient.merge(<-ctx.ServiceClient.opCh)
		}
		must.Error(t, ctx.syncOnce(syncPeriodic))
		services, _ := ctx.registered()
		must.Eq(t, []string{serviceID(refused, 0)}, services)
	})
}

// In the first minutes after the start of the client a service that it does not
// know is removed only if a task removed it. Consul may refuse that at first: it
// is not forgotten.
func TestServiceClient_Sync_RefusedRemovalInProbation(t *testing.T) {
	ci.Parallel(t)

	ctx, agent := setupRefusing(t)
	ctx.ServiceClient.deregisterProbationExpiry = time.Now().Add(time.Hour)
	must.NoError(t, ctx.ServiceClient.RegisterWorkload(ctx.Workload))
	must.NoError(t, ctx.syncOnce(syncNewOps))

	agent.refuse[serviceID(ctx.Workload, 0)] = true
	ctx.ServiceClient.RemoveWorkload(ctx.Workload)
	must.Error(t, ctx.syncOnce(syncNewOps))
	must.Error(t, ctx.syncOnce(syncPeriodic))

	clear(agent.refuse)
	must.NoError(t, ctx.syncOnce(syncPeriodic))
	services, _ := ctx.registered()
	must.SliceEmpty(t, services)
}

// A changed Connect service is registered once, also while another service is
// refused in each pass.
func TestServiceClient_Sync_ConnectBesideRefused(t *testing.T) {
	ci.Parallel(t)

	ctx, agent := setupRefusing(t)
	agent.refuse[serviceID(ctx.Workload, 0)] = true
	must.NoError(t, ctx.ServiceClient.RegisterWorkload(ctx.Workload))
	ctx.ServiceClient.merge(<-ctx.ServiceClient.opCh)

	sidecars := &sidecarAgent{MockAgent: ctx.FakeConsul}
	ctx.ServiceClient.agentAPI = &refusingSidecarAgent{sidecarAgent: sidecars, refusing: agent}
	must.NoError(t, ctx.ServiceClient.RegisterWorkload(connectWorkload()))
	must.Error(t, ctx.syncOnce(syncNewOps))
	for range 3 {
		must.Error(t, ctx.syncOnce(syncPeriodic))
	}
	must.Len(t, 1, sidecars.registered)
}

type refusingSidecarAgent struct {
	*sidecarAgent
	refusing *refusingAgent
}

func (a *refusingSidecarAgent) ServiceRegister(s *api.AgentServiceRegistration) error {
	if err := a.refusing.answer(s.ID); err != nil {
		return err
	}
	return a.sidecarAgent.ServiceRegister(s)
}

func (a *refusingSidecarAgent) ServiceDeregisterOpts(id string, q *api.QueryOptions) error {
	if err := a.refusing.answer(id); err != nil {
		return err
	}
	return a.sidecarAgent.ServiceDeregisterOpts(id, q)
}

// Without an answer of Consul the pass ends: each further request would wait for
// one as well.
func TestServiceClient_Sync_ConsulAway(t *testing.T) {
	ci.Parallel(t)

	ctx, agent := setupRefusing(t)
	agent.err = errors.New("connection refused")
	for range 5 {
		w := testWorkload()
		agent.refuse[serviceID(w, 0)] = true
		must.NoError(t, ctx.ServiceClient.RegisterWorkload(w))
		ctx.ServiceClient.merge(<-ctx.ServiceClient.opCh)
	}
	err := ctx.syncOnce(syncPeriodic)
	must.ErrorIs(t, err, agent.err)
	must.Eq(t, agent.err.Error(), err.Error(), must.Sprint("the error of one request"))
}

// The ID of a service ends with its port label. One that ends as the sidecar of
// a service does is removed as any other, and not together with that service.
func TestServiceClient_Sync_PortLabelLikeSidecar(t *testing.T) {
	ci.Parallel(t)

	ctx := setupFake(t)
	w := ctx.Workload
	other := w.Services[0].Copy()
	other.PortLabel = "x" + sidecarSuffix
	w.Services = append(w.Services, other)
	w.Networks[0].DynamicPorts = append(w.Networks[0].DynamicPorts, structs.Port{Label: other.PortLabel, Value: 1236})
	must.NoError(t, ctx.ServiceClient.RegisterWorkload(w))
	must.NoError(t, ctx.syncOnce(syncNewOps))

	// only the first one goes
	updated := w.Copy()
	updated.Services = updated.Services[1:]
	must.NoError(t, ctx.ServiceClient.UpdateWorkload(w, updated))
	must.NoError(t, ctx.syncOnce(syncNewOps))
	services, _ := ctx.registered()
	must.Eq(t, []string{serviceID(updated, 0)}, services)

	ctx.ServiceClient.RemoveWorkload(updated)
	must.NoError(t, ctx.syncOnce(syncNewOps))
	services, _ = ctx.registered()
	must.SliceEmpty(t, services)
}

// The sidecar that Consul made for a service is not removed as unknown.
func TestServiceClient_Sync_KeepsSidecar(t *testing.T) {
	ci.Parallel(t)

	ctx, refusing := setupRefusing(t)
	agent := &refusingSidecarAgent{sidecarAgent: &sidecarAgent{MockAgent: ctx.FakeConsul}, refusing: refusing}
	ctx.ServiceClient.agentAPI = agent
	w := connectWorkload()
	must.NoError(t, ctx.ServiceClient.RegisterWorkload(w))
	must.NoError(t, ctx.syncOnce(syncNewOps))

	listed, err := agent.ServicesWithFilterOpts("", nil)
	must.NoError(t, err)
	must.MapLen(t, 2, listed)
	sidecar := serviceID(w, 0) + sidecarSuffix
	must.True(t, isConnectSidecar(sidecar, listed))
	must.False(t, isConnectSidecar(serviceID(w, 0), listed))

	// a pass that tried to remove it would fail
	refusing.refuse[sidecar] = true
	must.NoError(t, ctx.syncOnce(syncPeriodic))
}
