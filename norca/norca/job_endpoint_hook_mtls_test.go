// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// regionLinkJob returns a job with one group of the region-link registry
// module: the module's own Envoy task "link" (TaskKind
// "region-link:<group>"), and the services of the group.
func regionLinkJob(group string, network *structs.NetworkResource, services ...*structs.Service) *structs.Job {
	job := mock.Job()
	job.ID = "region-link"
	tg := job.TaskGroups[0]
	tg.Name = group
	tg.Count = 1
	tg.Networks = structs.Networks{network}
	tg.Services = services
	link := tg.Tasks[0]
	link.Name = "link"
	link.Kind = structs.NewTaskKind("region-link", group)
	link.Driver = "docker"
	link.Config = map[string]any{"image": "envoyproxy/envoy:v1.40.1"}
	link.Services = nil
	return job
}

// checkRegionLinkInjection checks the group after the mtls hook: the module's
// task, plus exactly one injected Envoy task and one dynamic port for each of
// the sidecar mode services (in their order), none for the app mode service.
func checkRegionLinkInjection(t *testing.T, tg *structs.TaskGroup, sidecars []string) {
	t.Helper()

	wantTasks := []string{"link"}
	var wantPorts []string
	for _, s := range sidecars {
		wantTasks = append(wantTasks, structs.MTLSProxyPrefix+"-"+s)
		wantPorts = append(wantPorts, structs.MTLSProxyPortLabel(s))
	}
	var tasks []string
	for _, task := range tg.Tasks {
		tasks = append(tasks, task.Name)
	}
	must.Eq(t, wantTasks, tasks)
	var ports []string
	for _, p := range tg.Networks[0].DynamicPorts {
		ports = append(ports, p.Label)
		must.Eq(t, -1, p.To, must.Sprintf("port %q", p.Label))
	}
	must.Eq(t, wantPorts, ports)

	must.Eq(t, structs.NewTaskKind("region-link", tg.Name), tg.LookupTask("link").Kind)
	for _, s := range sidecars {
		proxy := tg.LookupTask(structs.MTLSProxyPrefix + "-" + s)
		must.Eq(t, structs.NewTaskKind(structs.MTLSProxyPrefix, s), proxy.Kind)
		must.NotNil(t, proxy.Lifecycle)
		must.Eq(t, structs.TaskLifecycleHookPrestart, proxy.Lifecycle.Hook)
		must.True(t, proxy.Lifecycle.Sidecar)
	}
}

// checkRegionLinkJob runs the mtls hook on a region-link group, first
// directly (Mutate then Validate, as the admission controllers do after
// canonicalization), then through Job.Register with every admission
// controller and the job validation.
func checkRegionLinkJob(t *testing.T, job *structs.Job, sidecars []string) {
	t.Helper()

	srv, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	hook := jobMTLSHook{srv: srv}

	direct := job.Copy()
	direct.Canonicalize()
	must.NoError(t, direct.TaskGroups[0].ValidateMTLSProxies())
	mutated, warnings, err := hook.Mutate(direct)
	must.NoError(t, err)
	must.SliceEmpty(t, warnings)
	checkRegionLinkInjection(t, mutated.TaskGroups[0], sidecars)
	warnings, err = hook.Validate(mutated)
	must.NoError(t, err)
	must.SliceEmpty(t, warnings)

	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, srv), "Job.Register", &structs.JobRegisterRequest{
		Job:          job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}, &resp))
	stored, err := srv.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.NotNil(t, stored)
	checkRegionLinkInjection(t, stored.TaskGroups[0], sidecars)
}

func TestJobMTLSHook_RegionLinkInboundShape(t *testing.T) {
	ci.Parallel(t)

	job := regionLinkJob("inbound",
		&structs.NetworkResource{Mode: "bridge", ReservedPorts: []structs.Port{{Label: "link", Value: 8443}}},
		&structs.Service{
			Name: "region-link", PortLabel: "link", Provider: structs.ServiceProviderNomad,
			MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeApp},
		},
		&structs.Service{
			Name: "region-link-in", PortLabel: "21000", Provider: structs.ServiceProviderNomad,
			MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeSidecar, Upstreams: []*structs.ServiceMTLSUpstream{
				{Name: "export-db", Service: "db", LocalPort: 21001},
			}},
		},
	)
	checkRegionLinkJob(t, job, []string{"region-link-in"})
}

func TestJobMTLSHook_RegionLinkOutboundShape(t *testing.T) {
	ci.Parallel(t)

	job := regionLinkJob("outbound",
		&structs.NetworkResource{Mode: "bridge"},
		&structs.Service{
			Name: "region-link-out", PortLabel: "21090", Provider: structs.ServiceProviderNomad,
			MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeApp},
		},
		&structs.Service{
			Name: "us-db", PortLabel: "21100", Provider: structs.ServiceProviderNomad,
			MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeSidecar},
		},
		&structs.Service{
			Name: "us-cache", PortLabel: "21101", Provider: structs.ServiceProviderNomad,
			MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeSidecar},
		},
	)
	checkRegionLinkJob(t, job, []string{"us-db", "us-cache"})
}
