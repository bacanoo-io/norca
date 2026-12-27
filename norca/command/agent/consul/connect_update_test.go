// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package consul

import (
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/consul/api"
	"github.com/shoenig/test/must"
)

// sidecarAgent is a Consul agent that lists the sidecar of a service as a
// service of its own, as Consul does, and keeps the registrations.
type sidecarAgent struct {
	*MockAgent
	registered []*api.AgentServiceRegistration
	err        error
}

func (a *sidecarAgent) ServiceRegister(service *api.AgentServiceRegistration) error {
	if a.err != nil {
		return a.err
	}
	a.registered = append(a.registered, service)
	return a.MockAgent.ServiceRegister(service)
}

func (a *sidecarAgent) ServicesWithFilterOpts(filter string, q *api.QueryOptions) (map[string]*api.AgentService, error) {
	services, err := a.MockAgent.ServicesWithFilterOpts(filter, q)
	if err != nil {
		return nil, err
	}
	for id, reg := range a.MockAgent.services[getNamespace(q)] {
		if reg.Connect == nil || reg.Connect.SidecarService == nil {
			continue
		}
		sidecar := reg.Connect.SidecarService
		tags := sidecar.Tags
		if len(tags) == 0 {
			tags = reg.Tags
		}
		services[id+sidecarSuffix] = &api.AgentService{
			Kind: api.ServiceKindConnectProxy, ID: id + sidecarSuffix, Tags: tags, Meta: sidecar.Meta, Proxy: sidecar.Proxy,
		}
	}
	return services, nil
}

func connectWorkload() *serviceregistration.WorkloadServices {
	w := testWorkload()
	w.Networks[0].DynamicPorts = append(w.Networks[0].DynamicPorts,
		structs.Port{Label: "proxy", Value: 2000, To: 2000}, structs.Port{Label: "health", Value: 2001})
	w.Services[0].Connect = &structs.ConsulConnect{SidecarService: &structs.ConsulSidecarService{
		Port: "proxy",
		Meta: map[string]string{"owner": "team"},
		Proxy: &structs.ConsulProxy{
			Config: map[string]any{"protocol": "http"},
			Expose: &structs.ConsulExposeConfig{Paths: []structs.ConsulExposePath{
				{Path: "/health", Protocol: "http", LocalPathPort: 8080, ListenerPort: "health"},
			}},
			Upstreams: []structs.ConsulUpstream{{DestinationName: "db", LocalBindPort: 5432}},
		},
	}}
	return w
}

// A changed setting of the sidecar reaches Consul when the allocation is
// updated in place.
func TestConsul_UpdateWorkload_Connect(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		change func(*structs.ConsulSidecarService)
		check  func(*testing.T, *api.AgentServiceRegistration)
	}{
		{
			name:   "meta",
			change: func(s *structs.ConsulSidecarService) { s.Meta = map[string]string{"owner": "other"} },
			check: func(t *testing.T, sidecar *api.AgentServiceRegistration) {
				must.Eq(t, map[string]string{"owner": "other"}, sidecar.Meta)
			},
		},
		{
			name:   "exposed path",
			change: func(s *structs.ConsulSidecarService) { s.Proxy.Expose = nil },
			check: func(t *testing.T, sidecar *api.AgentServiceRegistration) {
				must.SliceEmpty(t, sidecar.Proxy.Expose.Paths)
			},
		},
		{
			name:   "tcp check",
			change: func(s *structs.ConsulSidecarService) { s.DisableDefaultTCPCheck = true },
			check: func(t *testing.T, sidecar *api.AgentServiceRegistration) {
				must.Len(t, 1, sidecar.Checks)
			},
		},
		{
			name: "mesh gateway",
			change: func(s *structs.ConsulSidecarService) {
				s.Proxy.Upstreams[0].MeshGateway.Mode = "remote"
			},
			check: func(t *testing.T, sidecar *api.AgentServiceRegistration) {
				must.Eq(t, api.MeshGatewayModeRemote, sidecar.Proxy.Upstreams[0].MeshGateway.Mode)
			},
		},
		{
			name:   "proxy config",
			change: func(s *structs.ConsulSidecarService) { s.Proxy.Config["protocol"] = "grpc" },
			check: func(t *testing.T, sidecar *api.AgentServiceRegistration) {
				must.Eq(t, "grpc", sidecar.Proxy.Config["protocol"].(string))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupFake(t)
			agent := &sidecarAgent{MockAgent: ctx.FakeConsul}
			ctx.ServiceClient.agentAPI = agent

			old := connectWorkload()
			must.NoError(t, ctx.ServiceClient.RegisterWorkload(old))
			must.NoError(t, ctx.syncOnce(syncNewOps))
			must.Len(t, 1, agent.registered)

			// an update without a change registers nothing
			same := old.Copy()
			must.NoError(t, ctx.ServiceClient.UpdateWorkload(old, same))
			_ = ctx.syncOnce(syncNewOps)
			must.Len(t, 1, agent.registered)

			updated := same.Copy()
			tc.change(updated.Services[0].Connect.SidecarService)
			must.NoError(t, ctx.ServiceClient.UpdateWorkload(same, updated))

			// a registration that fails is made by the next sync
			agent.err = errors.New("no connection")
			must.Error(t, ctx.syncOnce(syncNewOps))
			agent.err = nil
			must.NoError(t, ctx.syncOnce(syncPeriodic))
			must.Len(t, 2, agent.registered)
			tc.check(t, agent.registered[1].Connect.SidecarService)

			// and only once
			must.NoError(t, ctx.syncOnce(syncPeriodic))
			must.Len(t, 2, agent.registered)
		})
	}
}

// The registration fills in ports and settings. They must not get into the
// service of the workload, which the next update is compared with.
func TestConsul_RegisterWorkload_KeepsService(t *testing.T) {
	ci.Parallel(t)

	gateway := func(g *structs.ConsulGateway, bind string) *serviceregistration.WorkloadServices {
		w := connectWorkload()
		g.Proxy = &structs.ConsulGatewayProxy{
			ConnectTimeout:            pointer.Of(time.Second),
			EnvoyGatewayBindAddresses: map[string]*structs.ConsulGatewayBindAddress{bind: {Address: "0.0.0.0"}},
		}
		w.Services[0].Connect = &structs.ConsulConnect{Gateway: g}
		w.Ports = structs.AllocatedPorts{
			{Label: "connect-terminating-taskname-service", Value: 3000},
			{Label: "connect-mesh-taskname-service-lan", Value: 3001},
			{Label: "x", Value: xPort},
		}
		return w
	}
	for name, w := range map[string]*serviceregistration.WorkloadServices{
		"sidecar":             connectWorkload(),
		"terminating gateway": gateway(&structs.ConsulGateway{Terminating: &structs.ConsulTerminatingConfigEntry{}}, "default"),
		"mesh gateway":        gateway(&structs.ConsulGateway{Mesh: &structs.ConsulMeshConfigEntry{}}, "lan"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := setupFake(t)
			before := w.Services[0].Copy()
			must.NoError(t, ctx.ServiceClient.RegisterWorkload(w))
			must.Eq(t, before, w.Services[0])
			must.NoError(t, ctx.syncOnce(syncNewOps))
		})
	}
}
