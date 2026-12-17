// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// The region-link registry module builds its gateway job from existing
// pieces only: in each group an app mode mtls service for the module's own
// Envoy task, and sidecar mode services whose injected Envoy tasks carry the
// mesh side. These tests pin the shapes the module relies on.

// regionLinkInboundGroup returns the inbound group of the region-link
// module: the link listener (app mode, on the published port "link") and
// the mesh side of the exports (sidecar mode on the numeric loopback port
// 21000, one upstream per exported service).
func regionLinkInboundGroup() *TaskGroup {
	return &TaskGroup{
		Name: "inbound",
		Networks: Networks{{
			Mode:          "bridge",
			ReservedPorts: []Port{{Label: "link", Value: 8443}},
		}},
		Services: []*Service{
			{
				Name: "region-link", PortLabel: "link", Provider: ServiceProviderNomad,
				MTLS: &ServiceMTLS{Mode: MTLSModeApp},
			},
			{
				Name: "region-link-in", PortLabel: "21000", Provider: ServiceProviderNomad,
				MTLS: &ServiceMTLS{Mode: MTLSModeSidecar, Upstreams: []*ServiceMTLSUpstream{
					{Name: "export-db", Service: "db", LocalPort: 21001},
				}},
			},
		},
		Tasks: []*Task{{Name: "link", Driver: "docker", Kind: NewTaskKind("region-link", "inbound")}},
	}
}

// regionLinkOutboundGroup returns the outbound group of the region-link
// module: the caller side of the link (app mode on the numeric port 21090)
// and one sidecar mode service per import, each on the numeric loopback port
// where the link Envoy listens for it.
func regionLinkOutboundGroup() *TaskGroup {
	return &TaskGroup{
		Name:     "outbound",
		Networks: Networks{{Mode: "bridge"}},
		Services: []*Service{
			{
				Name: "region-link-out", PortLabel: "21090", Provider: ServiceProviderNomad,
				MTLS: &ServiceMTLS{Mode: MTLSModeApp},
			},
			{
				Name: "us-db", PortLabel: "21100", Provider: ServiceProviderNomad,
				MTLS: &ServiceMTLS{Mode: MTLSModeSidecar},
			},
			{
				Name: "us-cache", PortLabel: "21101", Provider: ServiceProviderNomad,
				MTLS: &ServiceMTLS{Mode: MTLSModeSidecar},
			},
		},
		Tasks: []*Task{{Name: "link", Driver: "docker", Kind: NewTaskKind("region-link", "outbound")}},
	}
}

// checkRegionLinkGroup checks a region-link group: every service is valid,
// the sidecar mode services fit their group, and the module's own task is
// neither an mTLS proxy nor a task the client restarts or signals for a
// renewed certificate (its Envoy reads the files through SDS).
func checkRegionLinkGroup(t *testing.T, tg *TaskGroup, wantMTLS []string) {
	t.Helper()
	for _, s := range tg.Services {
		s.Canonicalize("region-link", tg.Name, "group", DefaultNamespace)
		must.NoError(t, s.Validate(), must.Sprintf("service %q", s.Name))
	}
	must.NoError(t, tg.ValidateMTLSProxies())

	var names []string
	for _, s := range tg.MTLSServices() {
		names = append(names, s.Name)
	}
	must.Eq(t, wantMTLS, names)

	link := tg.LookupTask("link")
	must.NotNil(t, link)
	must.False(t, link.Kind.IsMTLSProxy())
	cert, bundle := tg.MTLSChangeActions(link)
	must.True(t, cert.IsNoop())
	must.True(t, bundle.IsNoop())
}

func TestTaskGroup_RegionLinkInboundShape(t *testing.T) {
	ci.Parallel(t)

	checkRegionLinkGroup(t, regionLinkInboundGroup(), []string{"region-link", "region-link-in"})
}

func TestTaskGroup_RegionLinkOutboundShape(t *testing.T) {
	ci.Parallel(t)

	checkRegionLinkGroup(t, regionLinkOutboundGroup(), []string{"region-link-out", "us-db", "us-cache"})
}

// TestService_NumericPortWithNomadProvider checks that a service of the
// native catalog may name its port by number, which the region-link module
// uses for the loopback ports inside the group's network namespace.
func TestService_NumericPortWithNomadProvider(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		mtls *ServiceMTLS
	}{
		{name: "no mtls"},
		{name: "app mode", mtls: &ServiceMTLS{Mode: MTLSModeApp}},
		{name: "sidecar mode", mtls: &ServiceMTLS{Mode: MTLSModeSidecar}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{Name: "us-db", PortLabel: "21100", Provider: ServiceProviderNomad, MTLS: tc.mtls}
			s.Canonicalize("region-link", "outbound", "group", DefaultNamespace)
			must.NoError(t, s.Validate())
			must.Eq(t, "21100", s.PortLabel)
		})
	}
}
