// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestServiceMTLS_Validate(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		mtls *ServiceMTLS
		err  string
	}{
		{name: "nil"},
		{name: "app", mtls: &ServiceMTLS{Mode: MTLSModeApp}},
		{name: "default mode", mtls: &ServiceMTLS{}},
		{
			name: "sidecar",
			mtls: &ServiceMTLS{Mode: MTLSModeSidecar, Upstreams: []*ServiceMTLSUpstream{
				{Name: "db", Service: "postgres", LocalPort: 5432},
				{Name: "cache", Service: "redis", Namespace: "cache", LocalPort: 6379},
			}},
		},
		{name: "sidecar without upstreams", mtls: &ServiceMTLS{Mode: MTLSModeSidecar}},
		{name: "gateway", mtls: &ServiceMTLS{Mode: "gateway"}, err: ErrMTLSModeGateway.Error()},
		{
			name: "upstream without local port",
			mtls: &ServiceMTLS{Mode: MTLSModeSidecar, Upstreams: []*ServiceMTLSUpstream{{Name: "db", Service: "postgres"}}},
			err:  "local_port must be between 1 and 65535",
		},
		{
			name: "duplicate local port",
			mtls: &ServiceMTLS{Mode: MTLSModeSidecar, Upstreams: []*ServiceMTLSUpstream{
				{Name: "a", Service: "postgres", LocalPort: 5432}, {Name: "b", Service: "redis", LocalPort: 5432}}},
			err: "use the same local_port",
		},
		{
			name: "invalid upstream fields",
			mtls: &ServiceMTLS{Mode: MTLSModeSidecar, Upstreams: []*ServiceMTLSUpstream{{Name: "a/b", Service: "${x}", Namespace: "n s", LocalPort: 5432}}},
			err:  "may only contain",
		},
		{
			name: "upstream in app mode",
			mtls: &ServiceMTLS{Mode: MTLSModeApp, Upstreams: []*ServiceMTLSUpstream{{Name: "db", Service: "postgres", LocalPort: 5432}}},
			err:  "only used in mode",
		},
		{
			name: "invalid upstream",
			mtls: &ServiceMTLS{Mode: MTLSModeSidecar, Upstreams: []*ServiceMTLSUpstream{{Name: "db", LocalPort: 70000}}},
			err:  "requires a service",
		},
		{name: "bad mode", mtls: &ServiceMTLS{Mode: "magic"}, err: "mtls mode must be"},
		{name: "change mode restart", mtls: &ServiceMTLS{ChangeMode: MTLSChangeModeRestart}},
		{name: "change mode noop", mtls: &ServiceMTLS{ChangeMode: MTLSChangeModeNoop}},
		{name: "change mode signal", mtls: &ServiceMTLS{ChangeMode: MTLSChangeModeSignal, ChangeSignal: "sighup", ChangeOn: MTLSChangeOnBundle}},
		{name: "change on certificate", mtls: &ServiceMTLS{ChangeMode: MTLSChangeModeRestart, ChangeOn: MTLSChangeOnCertificate}},
		{name: "change on any", mtls: &ServiceMTLS{ChangeMode: MTLSChangeModeRestart, ChangeOn: MTLSChangeOnAny}},
		{name: "bad change mode", mtls: &ServiceMTLS{ChangeMode: "script"}, err: "mtls change_mode must be"},
		{name: "signal without signal", mtls: &ServiceMTLS{ChangeMode: MTLSChangeModeSignal}, err: "requires a change_signal"},
		{name: "signal with restart", mtls: &ServiceMTLS{ChangeMode: MTLSChangeModeRestart, ChangeSignal: "SIGHUP"}, err: "change_signal requires change_mode signal"},
		{name: "change on without mode", mtls: &ServiceMTLS{ChangeOn: MTLSChangeOnBundle}, err: "change_on requires change_mode"},
		{name: "bad change on", mtls: &ServiceMTLS{ChangeMode: MTLSChangeModeRestart, ChangeOn: "key"}, err: "mtls change_on must be"},
		{name: "change mode in sidecar mode", mtls: &ServiceMTLS{Mode: MTLSModeSidecar, ChangeMode: MTLSChangeModeRestart}, err: "Envoy reloads"},
		{name: "noop in sidecar mode", mtls: &ServiceMTLS{Mode: MTLSModeSidecar, ChangeMode: MTLSChangeModeNoop}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.mtls.Canonicalize()
			err := tc.mtls.Validate()
			if tc.err == "" {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, tc.err)
			}
		})
	}
}

func TestServiceMTLS_Validate_EnvoyRBAC(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		mtls *ServiceMTLS
		err  string
	}{
		{name: "app", mtls: &ServiceMTLS{Mode: MTLSModeApp, EnvoyRBAC: true}},
		{name: "default mode", mtls: &ServiceMTLS{EnvoyRBAC: true}},
		{name: "sidecar", mtls: &ServiceMTLS{Mode: MTLSModeSidecar, EnvoyRBAC: true}, err: "envoy_rbac needs mode app"},
		{name: "sidecar without", mtls: &ServiceMTLS{Mode: MTLSModeSidecar}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.mtls.Canonicalize()
			err := tc.mtls.Validate()
			if tc.err == "" {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, tc.err)
			}
		})
	}

	// the SNI name of the service is known before the task starts
	s := &Service{Name: "${NORCA_JOB_NAME}-db", Provider: ServiceProviderNomad, MTLS: &ServiceMTLS{EnvoyRBAC: true}}
	s.Canonicalize("job", "group", "task", "default")
	must.ErrorContains(t, s.Validate(), "envoy_rbac requires a service name that is not interpolated")
	s.Name = "us-db"
	must.NoError(t, s.Validate())

	// the field is copied and compared, so a change of it is a job change
	m := &ServiceMTLS{Mode: MTLSModeApp, EnvoyRBAC: true}
	c := m.Copy()
	must.True(t, c.EnvoyRBAC)
	must.True(t, c.Equal(m))
	c.EnvoyRBAC = false
	must.False(t, c.Equal(m))

	// and shown in the plan diff
	d := serviceMTLSDiff(c, m, false)
	must.NotNil(t, d)
	must.Eq(t, DiffTypeEdited, d.Type)
	must.Len(t, 1, d.Fields)
	must.Eq(t, "EnvoyRBAC", d.Fields[0].Name)
	must.Eq(t, "true", d.Fields[0].New)
}

func TestServiceMTLS_Validate_Link(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		mtls *ServiceMTLS
		err  string
	}{
		{name: "app", mtls: &ServiceMTLS{Mode: MTLSModeApp, Link: true}},
		{name: "default mode", mtls: &ServiceMTLS{Link: true}},
		{name: "app with envoy_rbac", mtls: &ServiceMTLS{Mode: MTLSModeApp, Link: true, EnvoyRBAC: true}},
		{name: "sidecar", mtls: &ServiceMTLS{Mode: MTLSModeSidecar, Link: true}, err: "mtls link needs mode app"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.mtls.Canonicalize()
			err := tc.mtls.Validate()
			if tc.err == "" {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, tc.err)
			}
		})
	}

	// the field is copied and compared, so a change of it is a job change
	m := &ServiceMTLS{Mode: MTLSModeApp, Link: true}
	c := m.Copy()
	must.True(t, c.Link)
	must.True(t, c.Equal(m))
	c.Link = false
	must.False(t, c.Equal(m))

	// and shown in the plan diff
	d := serviceMTLSDiff(c, m, false)
	must.NotNil(t, d)
	must.Eq(t, DiffTypeEdited, d.Type)
	must.Len(t, 1, d.Fields)
	must.Eq(t, "Link", d.Fields[0].Name)
	must.Eq(t, "true", d.Fields[0].New)
}

func TestTaskGroup_MTLSLink(t *testing.T) {
	ci.Parallel(t)

	var nilGroup *TaskGroup
	must.False(t, nilGroup.MTLSLink())

	tg := &TaskGroup{
		Services: []*Service{{Name: "api", MTLS: &ServiceMTLS{Mode: MTLSModeApp}}},
		Tasks:    []*Task{{Name: "envoy"}},
	}
	must.False(t, tg.MTLSLink())

	// a task service counts like a group service
	tg.Tasks[0].Services = []*Service{{Name: "link", MTLS: &ServiceMTLS{Mode: MTLSModeApp, Link: true}}}
	must.True(t, tg.MTLSLink())

	// a sidecar service never gets a link certificate
	tg.Tasks[0].Services = nil
	tg.Services = append(tg.Services, &Service{Name: "side", MTLS: &ServiceMTLS{Mode: MTLSModeSidecar, Link: true}})
	must.False(t, tg.MTLSLink())
}

func TestService_MTLSProvider(t *testing.T) {
	ci.Parallel(t)

	s := &Service{Name: "api", Provider: ServiceProviderConsul, MTLS: &ServiceMTLS{}}
	s.Canonicalize("job", "group", "task", "default")
	must.ErrorContains(t, s.Validate(), "mtls may only be set on services with provider nomad")

	s = &Service{Name: "api", Provider: ServiceProviderNomad, MTLS: &ServiceMTLS{}}
	s.Canonicalize("job", "group", "task", "default")
	must.NoError(t, s.Validate())
	must.Eq(t, MTLSModeApp, s.MTLS.Mode)

	c := s.Copy()
	must.True(t, c.Equal(s))
	c.MTLS.Mode = MTLSModeSidecar
	must.False(t, c.Equal(s))
	must.Eq(t, MTLSModeApp, s.MTLS.Mode)
}

func TestTaskGroup_MTLSServices(t *testing.T) {
	ci.Parallel(t)

	tg := &TaskGroup{
		Services: []*Service{{Name: "plain"}, {Name: "api", MTLS: &ServiceMTLS{}}},
		Tasks:    []*Task{{Name: "t", Services: []*Service{{Name: "admin", MTLS: &ServiceMTLS{}}}}},
	}
	services := tg.MTLSServices()
	must.Len(t, 2, services)
	must.Eq(t, "api", services[0].Name)
	must.Eq(t, "admin", services[1].Name)
	must.True(t, tg.UsesMTLS())
	must.True(t, (&Job{TaskGroups: []*TaskGroup{tg}}).UsesMTLS())
	must.False(t, (&TaskGroup{}).UsesMTLS())
	must.False(t, (*TaskGroup)(nil).UsesMTLS())
}

func TestMTLS_SPIFFEAndDNSNames(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, "spiffe://global.norca/ns/prod/job/web/group/frontend",
		MTLSWorkloadSPIFFEID("global.norca", "prod", "web", "frontend"))

	must.NoError(t, ValidateSPIFFESegment("job", "web-1.v2_x"))
	must.Error(t, ValidateSPIFFESegment("job", "web/periodic-123"))
	must.Error(t, ValidateSPIFFESegment("job", ".."))
	must.Error(t, ValidateSPIFFESegment("group", "with space"))
	must.NoError(t, ValidateSPIFFETrustDomain("eu-west.nomad"))
	must.Error(t, ValidateSPIFFETrustDomain("EU.nomad"))
	must.Error(t, ValidateSPIFFETrustDomain(""))

	must.Eq(t, []string{"api.service.prod.norca", "api.service.prod.eu.norca"},
		MTLSServiceDNSNames("API", "prod", "eu"))
	must.Eq(t, []string{"api.service.default.norca", "api.service.default.eu.norca", "api.service.norca"},
		MTLSServiceDNSNames("api", "default", "eu"))

	must.True(t, IsValidMTLSServiceName("api-v2"))
	must.False(t, IsValidMTLSServiceName("${NORCA_JOB_NAME}-api"))
}

func TestMTLSGroupDNSNames(t *testing.T) {
	ci.Parallel(t)

	services := []*Service{
		{Name: "web", MTLS: &ServiceMTLS{Mode: MTLSModeApp}},
		{Name: "${NORCA_JOB_NAME}-api", MTLS: &ServiceMTLS{Mode: MTLSModeApp}},
		{Name: "API", MTLS: &ServiceMTLS{Mode: MTLSModeSidecar}},
		// The same service at task level adds no name twice.
		{Name: "web", MTLS: &ServiceMTLS{Mode: MTLSModeApp}},
	}
	must.Eq(t, []string{
		"api.service.prod.eu.norca",
		"api.service.prod.norca",
		"web.service.prod.eu.norca",
		"web.service.prod.norca",
	}, MTLSGroupDNSNames(services, "prod", "eu"))

	must.Eq(t, []string{
		"web.service.default.eu.norca",
		"web.service.default.norca",
		"web.service.norca",
	}, MTLSGroupDNSNames(services[:2], DefaultNamespace, "eu"))

	must.SliceEmpty(t, MTLSGroupDNSNames(nil, "prod", "eu"))
	must.SliceEmpty(t, MTLSGroupDNSNames(services[1:2], "prod", "eu"))
}

func TestServiceIntention_Validate(t *testing.T) {
	ci.Parallel(t)

	i := &ServiceIntention{Source: "web", Destination: "api", Action: "ALLOW"}
	i.Canonicalize()
	must.Eq(t, DefaultNamespace, i.Namespace)
	must.Eq(t, DefaultNamespace, i.SourceNamespace)
	must.Eq(t, ServiceIntentionActionAllow, i.Action)
	must.NoError(t, i.Validate())
	must.Eq(t, "default/web -> default/api", i.Key())

	wild := &ServiceIntention{Namespace: "prod", SourceNamespace: "*", Source: "*", Destination: "*", Action: "deny"}
	wild.Canonicalize()
	must.NoError(t, wild.Validate())
	must.False(t, wild.SameKey(i))

	for _, bad := range []*ServiceIntention{
		{Source: "web", Destination: "api", Action: "maybe"},
		{Source: "", Destination: "api", Action: "allow"},
		{Source: "web", Destination: "a.b", Action: "allow"},
		{Namespace: "*", Source: "web", Destination: "api", Action: "allow"},
		{SourceNamespace: "bad ns", Source: "web", Destination: "api", Action: "allow"},
	} {
		bad.Canonicalize()
		must.Error(t, bad.Validate(), must.Sprintf("%#v", bad))
	}
}

func TestServiceDiff_MTLS(t *testing.T) {
	ci.Parallel(t)

	old := &Service{Name: "api", Provider: ServiceProviderNomad}
	new := old.Copy()
	new.MTLS = &ServiceMTLS{Mode: MTLSModeApp}
	diff := serviceDiff(old, new, false)
	must.NotNil(t, diff)
	var found *ObjectDiff
	for _, o := range diff.Objects {
		if o.Name == "MTLS" {
			found = o
		}
	}
	must.NotNil(t, found)
	must.Eq(t, DiffTypeAdded, found.Type)

	edited := new.Copy()
	edited.MTLS.Upstreams = []*ServiceMTLSUpstream{{Name: "db", Service: "postgres", LocalPort: 5432}}
	d := serviceMTLSDiff(new.MTLS, edited.MTLS, false)
	must.NotNil(t, d)
	must.Eq(t, DiffTypeEdited, d.Type)
	must.Len(t, 1, d.Objects)
	must.Nil(t, serviceMTLSDiff(new.MTLS, new.MTLS.Copy(), false))

	// the fields of upstreams are diffed
	namespace := edited.Copy()
	namespace.MTLS.Upstreams[0].Namespace = "db"
	d = serviceMTLSDiff(edited.MTLS, namespace.MTLS, false)
	must.NotNil(t, d)
	must.Len(t, 1, d.Objects)
	must.Len(t, 1, d.Objects[0].Fields)
	must.Eq(t, "Namespace", d.Objects[0].Fields[0].Name)
	must.Eq(t, "db", d.Objects[0].Fields[0].New)
}

func TestServiceMTLS_ChangeMode(t *testing.T) {
	ci.Parallel(t)

	m := &ServiceMTLS{ChangeMode: MTLSChangeModeSignal, ChangeSignal: "sighup", ChangeOn: MTLSChangeOnBundle}
	m.Canonicalize()
	must.Eq(t, "SIGHUP", m.ChangeSignal)
	must.Eq(t, MTLSModeApp, m.Mode)

	// Copy and Equal
	c := m.Copy()
	must.Eq(t, m, c)
	must.True(t, c.Equal(m))
	for _, edit := range []func(*ServiceMTLS){
		func(m *ServiceMTLS) { m.ChangeMode = MTLSChangeModeRestart },
		func(m *ServiceMTLS) { m.ChangeSignal = "SIGUSR1" },
		func(m *ServiceMTLS) { m.ChangeOn = MTLSChangeOnAny },
	} {
		e := m.Copy()
		edit(e)
		must.False(t, e.Equal(m))
		must.True(t, c.Equal(m))
	}

	// Diff
	edited := m.Copy()
	edited.ChangeMode, edited.ChangeSignal, edited.ChangeOn = MTLSChangeModeRestart, "", ""
	d := serviceMTLSDiff(m, edited, false)
	must.NotNil(t, d)
	must.Eq(t, DiffTypeEdited, d.Type)
	fields := map[string][2]string{}
	for _, f := range d.Fields {
		fields[f.Name] = [2]string{f.Old, f.New}
	}
	must.Eq(t, map[string][2]string{
		"ChangeMode":   {"signal", "restart"},
		"ChangeSignal": {"SIGHUP", ""},
		"ChangeOn":     {"bundle", ""},
	}, fields)

	// Not a destructive change of a sidecar.
	a := &TaskGroup{Services: []*Service{{Name: "api", MTLS: &ServiceMTLS{Mode: MTLSModeApp}}}}
	b := a.Copy()
	b.Services[0].MTLS.ChangeMode = MTLSChangeModeRestart
	must.False(t, MTLSProxiesChanged(a, b))
}

func TestTaskGroup_MTLSChangeActions(t *testing.T) {
	ci.Parallel(t)

	restart := MTLSChangeAction{Restart: true}
	signals := func(s ...string) MTLSChangeAction { return MTLSChangeAction{Signals: s} }
	app := func(name, mode, signal, on string) *Service {
		return &Service{Name: name, Provider: ServiceProviderNomad,
			MTLS: &ServiceMTLS{Mode: MTLSModeApp, ChangeMode: mode, ChangeSignal: signal, ChangeOn: on}}
	}

	tg := &TaskGroup{
		Name: "g",
		Services: []*Service{
			app("api", MTLSChangeModeSignal, "SIGHUP", ""),
			{Name: "plain", Provider: ServiceProviderNomad},
			{Name: "proxied", PortLabel: "8080", Provider: ServiceProviderNomad, MTLS: &ServiceMTLS{Mode: MTLSModeSidecar}},
		},
		Tasks: []*Task{
			{Name: "app"},
			{Name: "restarting", Services: []*Service{app("admin", MTLSChangeModeRestart, "", MTLSChangeOnBundle)}},
			{Name: "signals", Services: []*Service{
				app("a", MTLSChangeModeSignal, "SIGUSR1", MTLSChangeOnCertificate),
				app("b", MTLSChangeModeSignal, "SIGHUP", ""),
			}},
			{Name: "noop", Services: []*Service{app("n", "", "", "")}},
			{Name: "mtls-proxy-proxied", Kind: NewTaskKind(MTLSProxyPrefix, "proxied")},
			{Name: "connect-proxy-x", Kind: NewTaskKind(ConnectProxyPrefix, "x")},
		},
	}

	check := func(task string, cert, bundle MTLSChangeAction) {
		t.Helper()
		c, b := tg.MTLSChangeActions(tg.LookupTask(task))
		must.Eq(t, cert, c, must.Sprintf("task %s cert", task))
		must.Eq(t, bundle, b, must.Sprintf("task %s bundle", task))
	}
	// The group service applies to every task.
	check("app", signals("SIGHUP"), signals("SIGHUP"))
	// Restart wins over signals.
	check("restarting", signals("SIGHUP"), restart)
	// Signals add up, per trigger.
	check("signals", signals("SIGHUP", "SIGUSR1"), signals("SIGHUP"))
	check("noop", signals("SIGHUP"), signals("SIGHUP"))
	// Proxy tasks are left alone.
	check("mtls-proxy-proxied", MTLSChangeAction{}, MTLSChangeAction{})
	check("connect-proxy-x", MTLSChangeAction{}, MTLSChangeAction{})
	c, b := (*TaskGroup)(nil).MTLSChangeActions(nil)
	must.True(t, c.IsNoop())
	must.True(t, b.IsNoop())

	// The signals are required signals of the tasks.
	tg.Tasks[0].KillSignal = "SIGINT"
	required := (&Job{TaskGroups: []*TaskGroup{tg}}).RequiredSignals()
	must.Eq(t, map[string][]string{
		"app":        {"SIGHUP", "SIGINT"},
		"restarting": {"SIGHUP"},
		"signals":    {"SIGHUP", "SIGUSR1"},
		"noop":       {"SIGHUP"},
	}, required["g"])

	// Without a group service, the restart of a task service needs no signal.
	tg.Services = nil
	tg.Tasks[0].KillSignal = ""
	required = (&Job{TaskGroups: []*TaskGroup{tg}}).RequiredSignals()
	must.Eq(t, map[string][]string{"signals": {"SIGHUP", "SIGUSR1"}}, required["g"])
}

func TestTaskGroup_ValidateMTLSProxies(t *testing.T) {
	ci.Parallel(t)

	group := func(mode string, services ...*Service) *TaskGroup {
		return &TaskGroup{
			Name:     "g",
			Networks: Networks{{Mode: mode}},
			Services: services,
			Tasks:    []*Task{{Name: "app"}},
		}
	}
	sidecar := func(name, port string, localPorts ...int) *Service {
		m := &ServiceMTLS{Mode: MTLSModeSidecar}
		for i, p := range localPorts {
			m.Upstreams = append(m.Upstreams, &ServiceMTLSUpstream{Name: fmt.Sprint("u", i), Service: "db", LocalPort: p})
		}
		return &Service{Name: name, PortLabel: port, Provider: ServiceProviderNomad, MTLS: m}
	}

	must.NoError(t, group("bridge", sidecar("api", "8080", 5432), sidecar("admin", "9090", 6379)).ValidateMTLSProxies())
	must.NoError(t, group("host", &Service{Name: "api", MTLS: &ServiceMTLS{Mode: MTLSModeApp}}).ValidateMTLSProxies())

	must.ErrorContains(t, group("host", sidecar("api", "8080")).ValidateMTLSProxies(), "requires bridge networking")
	must.ErrorContains(t, group("bridge", sidecar("api", "")).ValidateMTLSProxies(), "requires the port of the application")
	must.ErrorContains(t, group("bridge", sidecar("api", "8080", 5432), sidecar("admin", "9090", 5432)).ValidateMTLSProxies(),
		"use the same upstream local_port")
	must.ErrorContains(t, group("bridge", sidecar("${NORCA_JOB_NAME}", "8080")).ValidateMTLSProxies(), "not interpolated")

	noNetwork := group("bridge", sidecar("api", "8080"))
	noNetwork.Networks = nil
	must.ErrorContains(t, noNetwork.ValidateMTLSProxies(), "exactly 1 network")

	taskLevel := group("bridge")
	taskLevel.Tasks[0].Services = []*Service{sidecar("api", "8080")}
	must.ErrorContains(t, taskLevel.ValidateMTLSProxies(), "only supported on group services")
}

// proxiesGroup returns a task group with a sidecar mode service "api" with
// the upstreams db and cache, and a service without mtls.
func proxiesGroup() *TaskGroup {
	return &TaskGroup{Services: []*Service{
		{Name: "api", PortLabel: "8080", MTLS: &ServiceMTLS{Mode: MTLSModeSidecar,
			Upstreams: []*ServiceMTLSUpstream{
				{Name: "db", Service: "postgres", LocalPort: 5432},
				{Name: "cache", Service: "redis", Namespace: "cache", LocalPort: 6379},
			}}},
		{Name: "plain", PortLabel: "http"},
	}}
}

// TestMTLSProxiesChanged_UpstreamsOnly checks that a change of only the
// upstreams of a sidecar is not destructive: the running Envoy task takes the
// new upstreams through its configuration files.
func TestMTLSProxiesChanged_UpstreamsOnly(t *testing.T) {
	ci.Parallel(t)

	a := proxiesGroup()
	must.False(t, MTLSProxiesChanged(a, a.Copy()))

	plain := a.Copy()
	plain.Services[1].Tags = []string{"x"}
	must.False(t, MTLSProxiesChanged(a, plain))

	cases := []struct {
		name string
		edit func(m *ServiceMTLS)
	}{
		{name: "upstream added", edit: func(m *ServiceMTLS) {
			m.Upstreams = append(m.Upstreams, &ServiceMTLSUpstream{Name: "queue", Service: "nats", LocalPort: 4222})
		}},
		{name: "upstream removed", edit: func(m *ServiceMTLS) { m.Upstreams = m.Upstreams[:1] }},
		{name: "local_port changed", edit: func(m *ServiceMTLS) { m.Upstreams[0].LocalPort = 5433 }},
		{name: "all at once", edit: func(m *ServiceMTLS) {
			m.Upstreams[1] = &ServiceMTLSUpstream{Name: "queue", Service: "nats", LocalPort: 4222}
			m.Upstreams[0].LocalPort = 5433
		}},
		{name: "all removed", edit: func(m *ServiceMTLS) { m.Upstreams = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := a.Copy()
			tc.edit(b.Services[0].MTLS)
			must.False(t, MTLSProxiesChanged(a, b))
			must.False(t, MTLSProxiesChanged(b, a))

			// the plan diff still shows the upstream change, as an edit
			d := serviceMTLSDiff(a.Services[0].MTLS, b.Services[0].MTLS, false)
			must.NotNil(t, d)
			must.Eq(t, DiffTypeEdited, d.Type)
			must.SliceNotEmpty(t, d.Objects)
			must.SliceEmpty(t, d.Fields)
		})
	}
}

// TestMTLSProxiesChanged_Destructive checks the changes of a sidecar the
// running Envoy task cannot take: they replace the allocations.
func TestMTLSProxiesChanged_Destructive(t *testing.T) {
	ci.Parallel(t)

	a := proxiesGroup()
	cases := []struct {
		name string
		edit func(tg *TaskGroup)
	}{
		{name: "sidecar service added", edit: func(tg *TaskGroup) {
			tg.Services = append(tg.Services, &Service{Name: "web", PortLabel: "8081",
				MTLS: &ServiceMTLS{Mode: MTLSModeSidecar}})
		}},
		{name: "sidecar service removed", edit: func(tg *TaskGroup) { tg.Services = tg.Services[1:] }},
		{name: "sidecar service renamed", edit: func(tg *TaskGroup) { tg.Services[0].Name = "api2" }},
		{name: "port label changed", edit: func(tg *TaskGroup) { tg.Services[0].PortLabel = "9090" }},
		{name: "mode changed", edit: func(tg *TaskGroup) { tg.Services[0].MTLS.Mode = MTLSModeApp }},
		{name: "change_mode changed", edit: func(tg *TaskGroup) {
			tg.Services[0].MTLS.ChangeMode = MTLSChangeModeRestart
		}},
		{name: "change_signal changed", edit: func(tg *TaskGroup) { tg.Services[0].MTLS.ChangeSignal = "SIGHUP" }},
		{name: "change_on changed", edit: func(tg *TaskGroup) {
			tg.Services[0].MTLS.ChangeOn = MTLSChangeOnBundle
		}},
		{name: "change_mode and upstreams changed", edit: func(tg *TaskGroup) {
			tg.Services[0].MTLS.ChangeMode = MTLSChangeModeRestart
			tg.Services[0].MTLS.Upstreams = nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := a.Copy()
			tc.edit(b)
			must.True(t, MTLSProxiesChanged(a, b))
			must.True(t, MTLSProxiesChanged(b, a))
		})
	}
}

func TestTaskKind_MTLS(t *testing.T) {
	ci.Parallel(t)

	must.True(t, NewTaskKind(MTLSProxyPrefix, "api").IsMTLSProxy())
	must.False(t, TaskKind(MTLSProxyPrefix+":").IsMTLSProxy())
	must.False(t, NewTaskKind(ConnectProxyPrefix, "api").IsMTLSProxy())
	must.Eq(t, "mtls-proxy-api", MTLSProxyPortLabel("api"))
}
