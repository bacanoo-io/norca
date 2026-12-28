// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
)

// shownFields returns the changed fields of the objects in the plan, with the
// names of the objects around them.
func shownFields(t *testing.T, old, new *TaskGroup) []string {
	t.Helper()
	diff, err := (&Job{ID: "web", TaskGroups: []*TaskGroup{old}}).Diff(&Job{ID: "web", TaskGroups: []*TaskGroup{new}}, false)
	must.NoError(t, err)

	var shown []string
	var walk func(path string, fields []*FieldDiff, objects []*ObjectDiff)
	walk = func(path string, fields []*FieldDiff, objects []*ObjectDiff) {
		for _, f := range fields {
			if f.Type != DiffTypeNone {
				shown = append(shown, fmt.Sprintf("%s%s: %q => %q", path, f.Name, f.Old, f.New))
			}
		}
		for _, o := range objects {
			walk(path+o.Name+".", o.Fields, o.Objects)
		}
	}
	for _, group := range diff.TaskGroups {
		walk("", group.Fields, group.Objects)
		for _, task := range group.Tasks {
			walk("", task.Fields, task.Objects)
		}
	}
	slices.Sort(shown)
	return shown
}

func groupWithArtifacts(artifacts ...*TaskArtifact) *TaskGroup {
	return &TaskGroup{Name: "g", Tasks: []*Task{{Name: "t", Artifacts: artifacts}}}
}

func groupWithService(s *Service) *TaskGroup {
	return &TaskGroup{Name: "g", Services: []*Service{s}}
}

// Several entries of a list may have the same key. The plan shows a change of
// each of them, not only of the last one.
func TestJobDiff_EntriesOfTheSameKey(t *testing.T) {
	ci.Parallel(t)

	artifacts := func(sources ...string) *TaskGroup {
		var list []*TaskArtifact
		for _, source := range sources {
			list = append(list, &TaskArtifact{GetterSource: source, RelativeDest: "local/"})
		}
		return groupWithArtifacts(list...)
	}
	checks := func(paths ...string) *TaskGroup {
		s := &Service{Name: "api", PortLabel: "http", Provider: ServiceProviderNomad}
		for _, path := range paths {
			s.Checks = append(s.Checks, &ServiceCheck{Type: "http", Path: path, Interval: time.Second, Timeout: time.Second})
		}
		s.Canonicalize("web", "g", "group", "default")
		return groupWithService(s)
	}
	upstreams := func(ports ...int) *TaskGroup {
		var list []ConsulUpstream
		for i, port := range ports {
			list = append(list, ConsulUpstream{DestinationName: "db", DestinationNamespace: fmt.Sprintf("ns%d", i), LocalBindPort: port})
		}
		return groupWithService(&Service{Name: "api", Connect: &ConsulConnect{
			SidecarService: &ConsulSidecarService{Proxy: &ConsulProxy{Upstreams: list}},
		}})
	}
	ingress := func(hosts ...string) *TaskGroup {
		var list []*ConsulIngressService
		for _, host := range hosts {
			list = append(list, &ConsulIngressService{Name: "*", Hosts: []string{host}})
		}
		return groupWithService(&Service{Name: "gw", Connect: &ConsulConnect{Gateway: &ConsulGateway{
			Ingress: &ConsulIngressConfigEntry{Listeners: []*ConsulIngressListener{{Port: 80, Protocol: "http", Services: list}}},
		}}})
	}
	constraints := func(n int) *TaskGroup {
		return &TaskGroup{Name: "g", Constraints: slices.Repeat([]*Constraint{{LTarget: "a", RTarget: "b", Operand: "="}}, n)}
	}

	const (
		check   = "Service.Check."
		proxy   = "Service.ConsulConnect.SidecarService.ConsulProxy.ConsulUpstreams."
		service = "Service.ConsulConnect.Gateway.Ingress.Listener.ConsulIngressService."
	)
	cases := []struct {
		name     string
		old, new *TaskGroup
		want     []string
	}{
		{
			name: "source of the first artifact",
			old:  artifacts("https://a/one", "https://a/two"), new: artifacts("https://a/other", "https://a/two"),
			want: []string{`Artifact.GetterSource: "https://a/one" => "https://a/other"`},
		},
		{
			name: "one more artifact",
			old:  artifacts("https://a/one"), new: artifacts("https://a/one", "https://a/two"),
			want: []string{
				`Artifact.GetterSource: "" => "https://a/two"`,
				`Artifact.RelativeDest: "" => "local/"`,
			},
		},
		{
			name: "path of the first check",
			old:  checks("/one", "/two"), new: checks("/other", "/two"),
			want: []string{check + `Path: "/one" => "/other"`},
		},
		{
			name: "port of the first upstream",
			old:  upstreams(1000, 9000), new: upstreams(2000, 9000),
			want: []string{proxy + `LocalBindPort: "1000" => "2000"`},
		},
		{
			name: "host of the first ingress service",
			old:  ingress("a", "b"), new: ingress("c", "b"),
			want: []string{service + `Hosts.Hosts: "" => "c"`, service + `Hosts.Hosts: "a" => ""`},
		},
		{
			name: "the same constraint once more",
			old:  constraints(1), new: constraints(2),
			want: []string{
				`Constraint.LTarget: "" => "a"`, `Constraint.Operand: "" => "="`, `Constraint.RTarget: "" => "b"`,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, shownFields(t, tc.old, tc.new))
			must.SliceEmpty(t, shownFields(t, tc.old, tc.old.Copy()))
		})
	}
}

// Mount flags and cipher suites have no order: the same ones in another order
// are the same job. A changed one is shown.
func TestJobDiff_Sets(t *testing.T) {
	ci.Parallel(t)

	flags := func(flags ...string) *TaskGroup {
		return &TaskGroup{Name: "g", Volumes: map[string]*VolumeRequest{
			"data": {Name: "data", Type: VolumeTypeCSI, MountOptions: &CSIMountOptions{MountFlags: flags}},
		}}
	}
	suites := func(suites ...string) *TaskGroup {
		return groupWithService(&Service{Name: "gw", Connect: &ConsulConnect{Gateway: &ConsulGateway{
			Ingress: &ConsulIngressConfigEntry{TLS: &ConsulGatewayTLSConfig{Enabled: true, CipherSuites: suites}},
		}}})
	}
	for name, tc := range map[string]struct {
		group func(...string) *TaskGroup
		path  string
	}{
		"mount flags":   {flags, "Volume.MountOptions.MountFlags.MountFlags"},
		"cipher suites": {suites, "Service.ConsulConnect.Gateway.Ingress.TLS.CipherSuites.CipherSuites"},
	} {
		t.Run(name, func(t *testing.T) {
			job := func(values ...string) *Job {
				tg := tc.group(values...)
				tg.Tasks = []*Task{{Name: "t", Resources: &Resources{}, LogConfig: &LogConfig{}}}
				return &Job{ID: "web", TaskGroups: []*TaskGroup{tg}}
			}
			old, reordered, changed := job("b", "a", "c"), job("c", "b", "a"), job("b", "a", "d")

			diff, err := old.Diff(reordered, true)
			must.NoError(t, err)
			must.Eq(t, DiffTypeNone, diff.Type)
			for _, group := range diff.TaskGroups {
				must.Eq(t, DiffTypeNone, group.Type)
				must.SliceEmpty(t, group.Objects)
			}
			must.False(t, old.SpecChanged(reordered))
			must.False(t, TasksUpdated(old, reordered, "g").Modified)
			must.Eq(t, job("b", "a", "c"), old, must.Sprint("the job keeps the order it was written in"))
			must.Eq(t, job("c", "b", "a"), reordered)

			must.Eq(t, []string{tc.path + `: "" => "d"`, tc.path + `: "c" => ""`},
				shownFields(t, old.TaskGroups[0], changed.TaskGroups[0]))
			must.True(t, old.SpecChanged(changed))
			must.True(t, TasksUpdated(old, changed, "g").Modified)
		})
	}
}

// The order of the arguments of a command, of the artifacts and of the
// templates counts.
func TestJobDiff_OrderOfLists(t *testing.T) {
	ci.Parallel(t)

	args := func(args ...string) *TaskGroup {
		return &TaskGroup{Name: "g", Tasks: []*Task{{Name: "t", Templates: []*Template{
			{DestPath: "local/x", ChangeScript: &ChangeScript{Command: "/reload", Args: args}},
		}}}}
	}
	artifacts := func(dests ...string) *TaskGroup {
		var list []*TaskArtifact
		for _, dest := range dests {
			list = append(list, &TaskArtifact{GetterSource: "https://a/" + dest, RelativeDest: dest})
		}
		return groupWithArtifacts(list...)
	}
	templates := func(dests ...string) *TaskGroup {
		var list []*Template
		for _, dest := range dests {
			list = append(list, &Template{DestPath: dest, EmbeddedTmpl: "of " + dest})
		}
		return &TaskGroup{Name: "g", Tasks: []*Task{{Name: "t", Templates: list}}}
	}
	added := func(dest string) []string {
		return []string{
			`Artifact.GetterSource: "" => "https://a/` + dest + `"`,
			`Artifact.RelativeDest: "" => "` + dest + `"`,
		}
	}

	cases := []struct {
		name     string
		old, new *TaskGroup
		want     []string
	}{
		{
			name: "arguments in another order",
			old:  args("-a", "-b"), new: args("-b", "-a"),
			want: []string{`Template.ChangeScript.Args.Args[0]: "-a" => "-b"`, `Template.ChangeScript.Args.Args[1]: "-b" => "-a"`},
		},
		{
			name: "an argument once more",
			old:  args("-v", "x"), new: args("-v", "x", "-v"),
			want: []string{`Template.ChangeScript.Args.Args[2]: "" => "-v"`},
		},
		{
			name: "artifacts in another order",
			old:  artifacts("local/a", "local/b", "local/c"), new: artifacts("local/b", "local/a", "local/c"),
			want: []string{
				`ArtifactOrder.RelativeDest[0]: "local/a" => "local/b"`,
				`ArtifactOrder.RelativeDest[1]: "local/b" => "local/a"`,
			},
		},
		{
			// the others are where they were, one after the other
			name: "a new artifact in front of the others",
			old:  artifacts("local/a", "local/b"), new: artifacts("local/c", "local/a", "local/b"),
			want: added("local/c"),
		},
		{
			name: "another order and a new artifact",
			old:  artifacts("local/a", "local/b"), new: artifacts("local/b", "local/c", "local/a"),
			want: append([]string{
				`ArtifactOrder.RelativeDest[0]: "local/a" => "local/b"`,
				`ArtifactOrder.RelativeDest[1]: "local/b" => "local/c"`,
				`ArtifactOrder.RelativeDest[2]: "" => "local/a"`,
			}, added("local/c")...),
		},
		{
			name: "templates in another order",
			old:  templates("local/a", "local/b", "local/c"), new: templates("local/b", "local/a", "local/c"),
			want: []string{
				`TemplateOrder.DestPath[0]: "local/a" => "local/b"`,
				`TemplateOrder.DestPath[1]: "local/b" => "local/a"`,
			},
		},
		{
			name: "a template less",
			old:  templates("local/a", "local/b", "local/c"), new: templates("local/b", "local/c"),
			want: []string{
				`Template.DestPath: "local/a" => ""`, `Template.EmbeddedTmpl: "of local/a" => ""`,
				`Template.Envvars: "false" => ""`, `Template.ErrMissingKey: "false" => ""`,
				`Template.Splay: "0" => ""`, `Template.VaultGrace: "0" => ""`,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slices.Sort(tc.want)
			must.Eq(t, tc.want, shownFields(t, tc.old, tc.new))
			must.SliceEmpty(t, shownFields(t, tc.old, tc.old.Copy()))
		})
	}
}

// The plan shows every field of a group and of a gateway that is new or that
// goes away.
func TestJobDiff_FieldsOfAddedAndDeleted(t *testing.T) {
	ci.Parallel(t)

	group := &TaskGroup{
		Name:                      "g",
		ShutdownDelay:             pointer.Of(5 * time.Second),
		StopAfterClientDisconnect: pointer.Of(6 * time.Second),
		MaxClientDisconnect:       pointer.Of(7 * time.Second),
		Preemptible:               pointer.Of(false),
	}
	gateway := &Service{Name: "gw", Connect: &ConsulConnect{Gateway: &ConsulGateway{
		Proxy: &ConsulGatewayProxy{ConnectTimeout: pointer.Of(time.Second)},
		Mesh:  &ConsulMeshConfigEntry{},
	}}}
	added, err := (&Job{ID: "web"}).Diff(&Job{ID: "web", TaskGroups: []*TaskGroup{group}}, false)
	must.NoError(t, err)
	must.Eq(t, []*FieldDiff{
		{Type: DiffTypeAdded, Name: "Count", New: "0"},
		{Type: DiffTypeAdded, Name: "MaxClientDisconnect", New: "7000000000"},
		{Type: DiffTypeAdded, Name: "Preemptible", New: "false"},
		{Type: DiffTypeAdded, Name: "ShutdownDelay", New: "5000000000"},
		{Type: DiffTypeAdded, Name: "StopAfterClientDisconnect", New: "6000000000"},
	}, added.TaskGroups[0].Fields)
	deleted, err := (&Job{ID: "web", TaskGroups: []*TaskGroup{group}}).Diff(&Job{ID: "web"}, false)
	must.NoError(t, err)
	must.Eq(t, []*FieldDiff{
		{Type: DiffTypeDeleted, Name: "Count", Old: "0"},
		{Type: DiffTypeDeleted, Name: "MaxClientDisconnect", Old: "7000000000"},
		{Type: DiffTypeDeleted, Name: "Preemptible", Old: "false"},
		{Type: DiffTypeDeleted, Name: "ShutdownDelay", Old: "5000000000"},
		{Type: DiffTypeDeleted, Name: "StopAfterClientDisconnect", Old: "6000000000"},
	}, deleted.TaskGroups[0].Fields)

	// A group without them has no line for them.
	plain, err := (&Job{ID: "web"}).Diff(&Job{ID: "web", TaskGroups: []*TaskGroup{{Name: "g"}}}, false)
	must.NoError(t, err)
	must.Eq(t, []*FieldDiff{{Type: DiffTypeAdded, Name: "Count", New: "0"}}, plain.TaskGroups[0].Fields)

	must.SliceContains(t, shownFields(t, &TaskGroup{Name: "g"}, groupWithService(gateway)),
		`Service.ConsulConnect.Gateway.Proxy.ConnectTimeout: "" => "1s"`)
	must.SliceContains(t, shownFields(t, groupWithService(gateway), &TaskGroup{Name: "g"}),
		`Service.ConsulConnect.Gateway.Proxy.ConnectTimeout: "1s" => ""`)

	// A mesh gateway has no fields of its own, but its block is shown.
	noMesh := &ConsulGateway{Proxy: gateway.Connect.Gateway.Proxy}
	mesh := connectGatewayDiff(noMesh, gateway.Connect.Gateway, false)
	must.Eq(t, []string{"Mesh Added: "}, diffLines(mesh.Objects))
	mesh = connectGatewayDiff(gateway.Connect.Gateway, noMesh, false)
	must.Eq(t, []string{"Mesh Deleted: "}, diffLines(mesh.Objects))
}
