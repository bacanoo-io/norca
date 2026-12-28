// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
)

func testServiceLookup() *ServiceLookup {
	return &ServiceLookup{
		Label:       "sentinels",
		Service:     "cache-sentinel",
		Datacenters: []string{"dc-1"},
		Min:         1,
		Timeout:     5 * time.Minute,
		Port:        true,
		Separator:   ",",
	}
}

func TestServiceLookup_CopyEqual(t *testing.T) {
	ci.Parallel(t)

	a := testServiceLookup()
	b := a.Copy()
	must.Eq(t, a, b)
	must.True(t, a.Equal(b))

	b.Datacenters[0] = "dc-2"
	must.Eq(t, "dc-1", a.Datacenters[0])
	must.False(t, a.Equal(b))

	b = a.Copy()
	b.Min = 3
	must.False(t, a.Equal(b))

	var nilLookup *ServiceLookup
	must.Nil(t, nilLookup.Copy())
	must.True(t, nilLookup.Equal(nil))
	must.False(t, a.Equal(nil))
}

func TestTaskDiff_ServiceLookups(t *testing.T) {
	ci.Parallel(t)

	old := &Task{Name: "t"}
	added := &Task{Name: "t", ServiceLookups: []*ServiceLookup{testServiceLookup()}}

	diff, err := old.Diff(added, false)
	must.NoError(t, err)
	var found *ObjectDiff
	for _, o := range diff.Objects {
		if o.Name == "ServiceLookup" {
			found = o
		}
	}
	must.NotNil(t, found)
	must.Eq(t, DiffTypeAdded, found.Type)
	var label *FieldDiff
	for _, f := range found.Fields {
		if f.Name == "Label" {
			label = f
		}
	}
	must.NotNil(t, label)
	must.Eq(t, "sentinels", label.New)

	changed := &Task{Name: "t", ServiceLookups: []*ServiceLookup{testServiceLookup()}}
	changed.ServiceLookups[0].Min = 3
	diff, err = added.Diff(changed, false)
	must.NoError(t, err)
	found = nil
	for _, o := range diff.Objects {
		if o.Name == "ServiceLookup" {
			found = o
		}
	}
	must.NotNil(t, found)
	must.Eq(t, DiffTypeEdited, found.Type)
	must.Len(t, 1, found.Fields)
	must.Eq(t, &FieldDiff{Type: DiffTypeEdited, Name: "Min", Old: "1", New: "3"}, found.Fields[0])

	// Deleting shows up too.
	diff, err = added.Diff(old, false)
	must.NoError(t, err)
	found = nil
	for _, o := range diff.Objects {
		if o.Name == "ServiceLookup" {
			found = o
		}
	}
	must.NotNil(t, found)
	must.Eq(t, DiffTypeDeleted, found.Type)
}

func TestServiceLookup_Validate(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		mutate func(l *ServiceLookup)
		want   string
	}{
		{"valid", func(l *ServiceLookup) {}, ""},
		{"min zero", func(l *ServiceLookup) { l.Min = 0 }, "min"},
		{"timeout zero", func(l *ServiceLookup) { l.Timeout = 0 }, "timeout"},
		{"separator empty", func(l *ServiceLookup) { l.Separator = "" }, "separator"},
		{"service empty", func(l *ServiceLookup) { l.Service = "" }, "service"},
		{"bad label", func(l *ServiceLookup) { l.Label = "Bad_Label!" }, "label"},
		{"service invalid", func(l *ServiceLookup) { l.Service = "my_cache" }, `service "my_cache" is invalid`},
		{"service dotted", func(l *ServiceLookup) { l.Service = "cache.db" }, `service "cache.db" is invalid`},
		{"service interpolated", func(l *ServiceLookup) { l.Service = "${NOMAD_JOB_NAME}-peers" }, "is not interpolated"},
		{"datacenters", func(l *ServiceLookup) { l.Datacenters = []string{"dc1", "dc-*"} }, ""},
		{"datacenter empty", func(l *ServiceLookup) { l.Datacenters = []string{"dc1", ""} }, "datacenter 2 must be a non-empty string"},
		{"datacenter interpolated", func(l *ServiceLookup) { l.Datacenters = []string{"${node.datacenter}"} }, `datacenter "${node.datacenter}" is not interpolated`},
		{"tag", func(l *ServiceLookup) { l.Tag = "primary" }, ""},
		{"tag interpolated", func(l *ServiceLookup) { l.Tag = "${meta.role}" }, `tag "${meta.role}" is not interpolated`},
		{"namespace", func(l *ServiceLookup) { l.Namespace = "data-1" }, ""},
		{"namespace wildcard", func(l *ServiceLookup) { l.Namespace = "*" }, "is a wildcard"},
		{"namespace pattern", func(l *ServiceLookup) { l.Namespace = "data-*" }, "is a wildcard"},
		{"namespace invalid", func(l *ServiceLookup) { l.Namespace = "data_1" }, `namespace "data_1" is invalid`},
		{"namespace interpolated", func(l *ServiceLookup) { l.Namespace = "${NOMAD_NAMESPACE}" }, "is not interpolated"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := testServiceLookup()
			tc.mutate(l)
			err := l.Validate()
			if tc.want == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.want)
		})
	}
}

func TestTask_ServiceLookupRefs(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, []ServiceLookupRef{{"a", "addresses"}, {"b", "count"}},
		ServiceLookupRefs("x ${service.a.addresses} y ${service.b.count} ${NOMAD_PORT_x}"))
	must.Nil(t, ServiceLookupRefs("none"))

	newTask := func() *Task {
		return &Task{
			Name:           "t",
			ServiceLookups: []*ServiceLookup{{Label: "a", Service: "web", Min: 1, Timeout: time.Minute, Separator: ","}},
		}
	}

	cases := []struct {
		name   string
		mutate func(task *Task)
		want   string
	}{
		{"none", func(task *Task) {}, ""},
		{"env ok", func(task *Task) { task.Env = map[string]string{"X": "${service.a.addresses}"} }, ""},
		{"env unknown label", func(task *Task) { task.Env = map[string]string{"X": "${service.b.addresses}"} }, `"b"`},
		{"env unknown attribute", func(task *Task) { task.Env = map[string]string{"X": "${service.a.hosts}"} }, "hosts"},
		{"config args ok", func(task *Task) {
			task.Config = map[string]any{"args": []any{"--peers", "${service.a.address}", "${service.a.count}"}}
		}, ""},
		{"config nested unknown label", func(task *Task) {
			task.Config = map[string]any{"nested": []map[string]any{{"k": []string{"${service.zz.count}"}}}}
		}, `"zz"`},
		{"no attribute", func(task *Task) { task.Env = map[string]string{"X": "${service.a}"} }, "${service.a}"},
		{"unclosed", func(task *Task) { task.Env = map[string]string{"X": "${service.a"} }, "${service.a"},
		{"nested interpolation", func(task *Task) { task.Env = map[string]string{"X": "${service.${Y}.addresses}"} }, "malformed"},
		{"config no attribute", func(task *Task) { task.Config = map[string]any{"args": []any{"${service.a}"}} }, "malformed"},
		{"nil lookup", func(task *Task) { task.ServiceLookups = append(task.ServiceLookups, nil) }, "is empty"},
		{"duplicate label", func(task *Task) {
			task.ServiceLookups = append(task.ServiceLookups, task.ServiceLookups[0].Copy())
		}, "duplicate"},
		{"template", func(task *Task) {
			task.Templates = []*Template{{DestPath: "local/x.conf", EmbeddedTmpl: "${service.a.addresses}"}}
		}, "local/x.conf"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := newTask()
			tc.mutate(task)
			err := task.validateServiceLookups()
			if tc.want == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.want)
		})
	}
}

func TestJob_ServiceLookupRefsOutsideTask(t *testing.T) {
	ci.Parallel(t)

	for name, mutate := range map[string]func(j *Job){
		"group service tag": func(j *Job) {
			j.TaskGroups[0].Services = []*Service{{Name: "s", Tags: []string{"${service.a.addresses}"}}}
		},
		"task service meta": func(j *Job) {
			j.TaskGroups[0].Tasks[0].Services = []*Service{{Name: "s", Meta: map[string]string{"k": "${service.a.count}"}}}
		},
		"check arg": func(j *Job) {
			j.TaskGroups[0].Services = []*Service{{Name: "s", Checks: []*ServiceCheck{{Name: "c", Args: []string{"${service.a.address}"}}}}}
		},
		"task meta":  func(j *Job) { j.TaskGroups[0].Tasks[0].Meta = map[string]string{"k": "${service.a.count}"} },
		"job meta":   func(j *Job) { j.Meta = map[string]string{"k": "${service.a.count}"} },
		"group meta": func(j *Job) { j.TaskGroups[0].Meta = map[string]string{"k": "${service.a.count}"} },
	} {
		t.Run(name, func(t *testing.T) {
			j := &Job{Namespace: "default", TaskGroups: []*TaskGroup{{Name: "g", Tasks: []*Task{{Name: "t"}}}}}
			mutate(j)
			must.ErrorContains(t, j.validateServiceLookupsMet(), "${service.")
		})
	}
}

func TestJob_ServiceLookupNeverMet(t *testing.T) {
	ci.Parallel(t)

	web := []*Service{{Name: "web"}}
	webWithCheck := []*Service{{Name: "web", Checks: []*ServiceCheck{{Name: "c"}}}}
	waits := func(tg *TaskGroup) *TaskGroup {
		lookup := testServiceLookup()
		lookup.Service = "web"
		tg.Tasks[0].ServiceLookups = []*ServiceLookup{lookup}
		return tg
	}
	group := func(name string, groupSvc, taskSvc []*Service) *TaskGroup {
		return &TaskGroup{Name: name, Services: groupSvc, Tasks: []*Task{{Name: name + "-task", Services: taskSvc}}}
	}
	inNamespace := func(tg *TaskGroup, namespace string) *TaskGroup {
		tg.Tasks[0].ServiceLookups[0].Namespace = namespace
		return tg
	}

	for _, tc := range []struct {
		name    string
		groups  []*TaskGroup
		refused bool
	}{
		{"task service of the same group", []*TaskGroup{waits(group("g", nil, web))}, true},
		{"group service with a check", []*TaskGroup{waits(group("g", webWithCheck, nil))}, true},
		{"namespace equal to the job's", []*TaskGroup{inNamespace(waits(group("g", nil, web)), "default")}, true},
		{"other namespace", []*TaskGroup{inNamespace(waits(group("g", nil, web)), "other")}, false},
		{"group service without checks", []*TaskGroup{waits(group("g", web, nil))}, false},
		{"service of another group only", []*TaskGroup{waits(group("g", nil, nil)), group("other", nil, web)}, false},
		{"task service of another group too", []*TaskGroup{waits(group("g", nil, web)), group("other", nil, web)}, false},
		{"group service of another group too", []*TaskGroup{waits(group("g", nil, web)), group("other", webWithCheck, nil)}, false},
		{"another group without the service", []*TaskGroup{waits(group("g", nil, web)), group("other", nil, nil)}, true},
		{"two groups that wait for each other", []*TaskGroup{waits(group("g", nil, web)), waits(group("other", nil, web))}, true},
		{"another group that waits, with a group service without checks", []*TaskGroup{waits(group("g", nil, web)), waits(group("other", web, nil))}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (&Job{Namespace: "default", TaskGroups: tc.groups}).validateServiceLookupsMet()
			if !tc.refused {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, `waits for service "web"`)
			must.ErrorContains(t, err, "group service without checks")
		})
	}
}

func TestTask_Validate_ServiceLookups(t *testing.T) {
	ci.Parallel(t)

	task := &Task{Name: "t", Env: map[string]string{"X": "${service.nope.addresses}"}}
	err := task.Validate(JobTypeService, &TaskGroup{EphemeralDisk: DefaultEphemeralDisk()})
	must.ErrorContains(t, err, `no service_lookup "nope"`)
}

func TestJob_Validate_ServiceLookupNeverMet(t *testing.T) {
	ci.Parallel(t)

	j := testJob()
	lookup := testServiceLookup()
	lookup.Service = "web"
	j.TaskGroups[0].Tasks[0].ServiceLookups = []*ServiceLookup{lookup}
	j.TaskGroups[0].Tasks[0].Services = []*Service{{Name: "web"}}
	must.ErrorContains(t, j.Validate(), "group service without checks")
}

// TestJob_Validate_ServiceLookupRefFields covers the fields the client
// interpolates besides the env and config of a task. A reference is refused
// where its text would stay, and accepted where it is resolved.
func TestJob_Validate_ServiceLookupRefFields(t *testing.T) {
	ci.Parallel(t)

	const (
		ref     = "${service.sentinels.address}"
		unknown = "${service.nope.address}"
		only    = "uses a ${service.} reference: only the env and config"
	)

	// connect puts a Connect block on the service of the group.
	connect := func(c *ConsulConnect) func(tg *TaskGroup, task *Task) {
		return func(tg *TaskGroup, _ *Task) { tg.Services[0].Connect = c }
	}
	proxy := func(p *ConsulProxy) func(tg *TaskGroup, task *Task) {
		return connect(&ConsulConnect{SidecarService: &ConsulSidecarService{Proxy: p}})
	}
	upstream := func(u ConsulUpstream) func(tg *TaskGroup, task *Task) {
		return proxy(&ConsulProxy{Upstreams: []ConsulUpstream{u}})
	}
	ingress := func(p *ConsulGatewayProxy, s *ConsulIngressService) func(tg *TaskGroup, task *Task) {
		if p != nil {
			p.ConnectTimeout = pointer.Of(time.Second)
		}
		return connect(&ConsulConnect{Gateway: &ConsulGateway{
			Proxy: p,
			Ingress: &ConsulIngressConfigEntry{Listeners: []*ConsulIngressListener{{
				Port: 8080, Protocol: "http", Services: []*ConsulIngressService{s},
			}}},
		}})
	}
	dns := func(d *DNSConfig) func(tg *TaskGroup, task *Task) {
		return func(tg *TaskGroup, _ *Task) { tg.Networks[0].DNS = d }
	}
	tmpl := func(src, dest string) func(tg *TaskGroup, task *Task) {
		return func(_ *TaskGroup, task *Task) {
			task.Templates = []*Template{{SourcePath: src, DestPath: dest, ChangeMode: TemplateChangeModeNoop}}
		}
	}

	cases := []struct {
		name   string
		mutate func(tg *TaskGroup, task *Task)
		want   string // empty when the job is valid
	}{
		{"none", func(*TaskGroup, *Task) {}, ""},

		// The artifacts are fetched and the volumes mounted before the
		// lookups are resolved.
		{"artifact source", func(_ *TaskGroup, task *Task) {
			task.Artifacts[0].GetterSource = "http://" + ref + "/app.tgz"
		}, "artifact 1 source " + only},
		{"artifact destination", func(_ *TaskGroup, task *Task) {
			task.Artifacts[0].RelativeDest = "local/" + ref
		}, "artifact 1 destination " + only},
		{"artifact option", func(_ *TaskGroup, task *Task) {
			task.Artifacts[0].GetterOptions = map[string]string{"checksum": "file:http://" + ref + "/sums"}
		}, `artifact 1 option "checksum" ` + only},
		{"artifact header", func(_ *TaskGroup, task *Task) {
			task.Artifacts[0].GetterHeaders = map[string]string{"X-Peer": ref}
		}, `artifact 1 header "X-Peer" ` + only},
		{"artifact unknown label", func(_ *TaskGroup, task *Task) {
			task.Artifacts[0].GetterSource = "http://" + unknown + "/app.tgz"
		}, "artifact 1 source " + only},
		{"volume mount destination", func(tg *TaskGroup, task *Task) {
			tg.Volumes = map[string]*VolumeRequest{"data": {Name: "data", Type: VolumeTypeHost, Source: "data"}}
			task.VolumeMounts = []*VolumeMount{{Volume: "data", Destination: "/data/" + ref, PropagationMode: VolumeMountPropagationPrivate}}
		}, "volume_mount 1 destination " + only},

		// The templates are set up after the lookups are resolved.
		{"template paths", tmpl("local/"+ref+".tpl", "local/"+ref+".conf"), ""},
		{"template source unknown label", tmpl("local/"+unknown, "local/a.conf"), `template 1 source references ${service.nope.address}, but the task has no service_lookup "nope"`},
		{"template destination unknown label", tmpl("local/a.tpl", "local/"+unknown), `template 1 destination references ${service.nope.address}, but the task has no service_lookup "nope"`},
		{"template destination malformed", tmpl("local/a.tpl", "local/${service.sentinels}"), "template 1 destination has the malformed reference"},

		// The hostname is set for the allocation, the DNS servers for each
		// task, with its own lookups.
		{"network hostname", func(tg *TaskGroup, _ *Task) { tg.Networks[0].Hostname = "h-" + ref }, `group "web" network hostname ` + only},
		{"network dns", dns(&DNSConfig{Servers: []string{ref}, Searches: []string{ref}, Options: []string{ref}}), ""},
		{"network dns server unknown label", dns(&DNSConfig{Servers: []string{unknown}}), `group "web" network dns server references ${service.nope.address}, but no task of the group has a service_lookup "nope"`},
		{"network dns search unknown label", dns(&DNSConfig{Searches: []string{unknown}}), `group "web" network dns search references`},
		{"network dns option unknown label", dns(&DNSConfig{Options: []string{unknown}}), `group "web" network dns option references`},

		// The services of a group are registered without the lookups.
		{"group service meta name", func(tg *TaskGroup, _ *Task) {
			tg.Services[0].Meta = map[string]string{ref: "v"}
		}, "meta name " + only},
		{"group service canary meta name", func(tg *TaskGroup, _ *Task) {
			tg.Services[0].CanaryMeta = map[string]string{ref: "v"}
		}, "canary meta name " + only},
		{"group service tagged address name", func(tg *TaskGroup, _ *Task) {
			tg.Services[0].TaggedAddresses = map[string]string{ref: "10.0.0.1"}
		}, "tagged address name " + only},
		{"sidecar port", connect(&ConsulConnect{SidecarService: &ConsulSidecarService{Port: ref}}), "connect sidecar_service port " + only},
		{"sidecar tag", connect(&ConsulConnect{SidecarService: &ConsulSidecarService{Tags: []string{ref}}}), "connect sidecar_service tag " + only},
		{"proxy local service address", proxy(&ConsulProxy{LocalServiceAddress: ref}), "connect proxy local_service_address " + only},
		{"proxy config", proxy(&ConsulProxy{Config: map[string]any{"k": ref}}), `connect proxy config "k" ` + only},
		{"proxy config name", proxy(&ConsulProxy{Config: map[string]any{ref: 1}}), "connect proxy config name " + only},
		{"proxy expose path", proxy(&ConsulProxy{Expose: &ConsulExposeConfig{Paths: []ConsulExposePath{{Path: "/" + ref}}}}), "connect proxy expose path " + only},
		{"proxy expose protocol", proxy(&ConsulProxy{Expose: &ConsulExposeConfig{Paths: []ConsulExposePath{{Protocol: ref}}}}), "connect proxy expose path " + only},
		{"proxy expose listener port", proxy(&ConsulProxy{Expose: &ConsulExposeConfig{Paths: []ConsulExposePath{{ListenerPort: ref}}}}), "connect proxy expose path " + only},
		{"upstream destination name", upstream(ConsulUpstream{DestinationName: ref}), "connect upstream " + only},
		{"upstream datacenter", upstream(ConsulUpstream{DestinationName: "db", Datacenter: ref}), "connect upstream " + only},
		{"upstream local bind address", upstream(ConsulUpstream{DestinationName: "db", LocalBindAddress: ref}), "connect upstream " + only},
		{"upstream config", upstream(ConsulUpstream{DestinationName: "db", Config: map[string]any{"k": ref}}), `connect upstream config "k" ` + only},
		{"gateway bind address", ingress(&ConsulGatewayProxy{EnvoyGatewayBindAddresses: map[string]*ConsulGatewayBindAddress{
			"a": {Address: ref, Port: 80}}}, &ConsulIngressService{Name: "db"}), `connect gateway bind address "a" ` + only},
		{"gateway bind address name", ingress(&ConsulGatewayProxy{EnvoyGatewayBindAddresses: map[string]*ConsulGatewayBindAddress{
			ref: {Address: "10.0.0.1", Port: 80}}}, &ConsulIngressService{Name: "db"}), "connect gateway bind address name " + only},
		{"gateway proxy config", ingress(&ConsulGatewayProxy{Config: map[string]any{"k": ref}}, &ConsulIngressService{Name: "db"}), `connect gateway proxy config "k" ` + only},
		{"ingress service name", ingress(nil, &ConsulIngressService{Name: ref}), "connect gateway ingress service " + only},
		{"ingress service host", ingress(nil, &ConsulIngressService{Name: "db", Hosts: []string{ref}}), "connect gateway ingress service " + only},

		// Text the client does not interpolate is left alone.
		{"not interpolated", func(tg *TaskGroup, task *Task) {
			task.Artifacts[0].GetterOptions = map[string]string{ref: "v"}
			task.Artifacts[0].GetterHeaders = map[string]string{ref: "v"}
			tg.Services[0].Connect = &ConsulConnect{SidecarService: &ConsulSidecarService{Meta: map[string]string{"k": ref}}}
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := testJob()
			tg := j.TaskGroups[0]
			task := tg.Tasks[0]
			task.ServiceLookups = []*ServiceLookup{testServiceLookup()}
			tc.mutate(tg, task)

			err := j.Validate()
			if tc.want == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.want)
		})
	}
}
