// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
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

	check := []*ServiceCheck{{Name: "c"}}
	newJob := func(namespace string, groupSvc, taskSvc []*Service) *Job {
		lookup := testServiceLookup()
		lookup.Service = "web"
		lookup.Namespace = namespace
		return &Job{
			Namespace: "default",
			TaskGroups: []*TaskGroup{
				{Name: "g", Services: groupSvc, Tasks: []*Task{{Name: "t", ServiceLookups: []*ServiceLookup{lookup}, Services: taskSvc}}},
				{Name: "other", Services: []*Service{{Name: "web", Checks: check}}, Tasks: []*Task{{Name: "o", Services: []*Service{{Name: "web"}}}}},
			},
		}
	}

	t.Run("task service of the same group", func(t *testing.T) {
		err := newJob("", nil, []*Service{{Name: "web"}}).validateServiceLookupsMet()
		must.ErrorContains(t, err, "web")
		must.ErrorContains(t, err, "group service without checks")
	})
	t.Run("group service with a check", func(t *testing.T) {
		err := newJob("", []*Service{{Name: "web", Checks: check}}, nil).validateServiceLookupsMet()
		must.ErrorContains(t, err, "web")
		must.ErrorContains(t, err, "group service without checks")
	})
	t.Run("namespace equal to the job's", func(t *testing.T) {
		err := newJob("default", nil, []*Service{{Name: "web"}}).validateServiceLookupsMet()
		must.ErrorContains(t, err, "group service without checks")
	})
	t.Run("group service without checks", func(t *testing.T) {
		must.NoError(t, newJob("", []*Service{{Name: "web"}}, nil).validateServiceLookupsMet())
	})
	t.Run("service of another group only", func(t *testing.T) {
		must.NoError(t, newJob("", nil, nil).validateServiceLookupsMet())
	})
	t.Run("other namespace", func(t *testing.T) {
		must.NoError(t, newJob("other", nil, []*Service{{Name: "web"}}).validateServiceLookupsMet())
	})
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
