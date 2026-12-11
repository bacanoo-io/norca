// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func metricsTestGroup() *TaskGroup {
	return &TaskGroup{
		Name: "api",
		Networks: []*NetworkResource{{
			Mode:          "bridge",
			DynamicPorts:  []Port{{Label: "http", To: 8080}},
			ReservedPorts: []Port{{Label: "admin", Value: 9000}},
		}},
	}
}

func TestValidAppMetricName(t *testing.T) {
	ci.Parallel(t)

	must.True(t, ValidAppMetricName("http_requests_in_flight"))
	must.True(t, ValidAppMetricName("q9"))
	must.True(t, ValidAppMetricName(strings.Repeat("a", 64)))
	must.False(t, ValidAppMetricName(""))
	must.False(t, ValidAppMetricName(strings.Repeat("a", 65)))
	must.False(t, ValidAppMetricName("Http"))
	must.False(t, ValidAppMetricName("a-b"))
	must.False(t, ValidAppMetricName("a.b"))
}

func TestTaskGroupMetrics_Validate(t *testing.T) {
	ci.Parallel(t)

	seventeen := make([]string, 17)
	for i := range seventeen {
		seventeen[i] = "n" + strings.Repeat("a", i)
	}
	sixteen := seventeen[:16]

	valid := func(mut func(m *TaskGroupMetrics)) *TaskGroupMetrics {
		m := &TaskGroupMetrics{Port: "http", Path: "/metrics", Format: "prometheus", Include: []string{"q"}}
		if mut != nil {
			mut(m)
		}
		return m
	}

	cases := []struct {
		name string
		m    *TaskGroupMetrics
		want string // empty: valid
	}{
		{"valid", valid(nil), ""},
		{"reserved port label", valid(func(m *TaskGroupMetrics) { m.Port = "admin" }), ""},
		{"16 names", valid(func(m *TaskGroupMetrics) { m.Include = sixteen }), ""},
		{"17 names", valid(func(m *TaskGroupMetrics) { m.Include = seventeen }), "at most 16 names"},
		{"uppercase name", valid(func(m *TaskGroupMetrics) { m.Include = []string{"Http"} }), "invalid name"},
		{"65 character name", valid(func(m *TaskGroupMetrics) { m.Include = []string{strings.Repeat("a", 65)} }), "invalid name"},
		{"64 character name", valid(func(m *TaskGroupMetrics) { m.Include = []string{strings.Repeat("a", 64)} }), ""},
		{"duplicate name", valid(func(m *TaskGroupMetrics) { m.Include = []string{"q", "q"} }), "duplicate name"},
		{"empty include", valid(func(m *TaskGroupMetrics) { m.Include = nil }), "include must name at least one value"},
		{"unknown port", valid(func(m *TaskGroupMetrics) { m.Port = "web" }), `port "web" is not a port label of the group`},
		{"unknown format", valid(func(m *TaskGroupMetrics) { m.Format = "xml" }), `format must be "prometheus" or "json"`},
		{"json format", valid(func(m *TaskGroupMetrics) { m.Format = "json" }), ""},
		{"relative path", valid(func(m *TaskGroupMetrics) { m.Path = "metrics" }), "path must start with /"},
		{"path with a query", valid(func(m *TaskGroupMetrics) { m.Path = "/metrics?format=json" }), "path must not hold a query"},
		{"path with a fragment", valid(func(m *TaskGroupMetrics) { m.Path = "/metrics#top" }), "path must not hold a query"},
		{"nested path", valid(func(m *TaskGroupMetrics) { m.Path = "/admin/metrics" }), ""},
		{"interval below one second", valid(func(m *TaskGroupMetrics) { m.Interval = 500 * time.Millisecond }), "interval must be at least 1s"},
		{"interval zero", valid(func(m *TaskGroupMetrics) { m.Interval = 0 }), ""},
		{"interval one second", valid(func(m *TaskGroupMetrics) { m.Interval = time.Second }), ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.m.Validate(metricsTestGroup())
			if tc.want == "" {
				must.NoError(t, err)
				return
			}
			must.Error(t, err)
			must.StrContains(t, err.Error(), tc.want)
		})
	}
}

func TestTaskGroup_Validate_Metrics(t *testing.T) {
	ci.Parallel(t)

	j := testJob()
	tg := j.TaskGroups[0]
	tg.Networks = metricsTestGroup().Networks
	tg.Metrics = &TaskGroupMetrics{Port: "web", Include: []string{"q"}}

	err := tg.Validate(j)
	must.Error(t, err)
	must.StrContains(t, err.Error(), `port "web" is not a port label of the group`)
}

func TestTaskGroupMetrics_Includes(t *testing.T) {
	ci.Parallel(t)

	m := &TaskGroupMetrics{Include: []string{"a", "b"}}
	must.True(t, m.Includes("a"))
	must.False(t, m.Includes("c"))
	var nilM *TaskGroupMetrics
	must.False(t, nilM.Includes("a"))
}

func TestTaskGroupMetrics_Canonicalize(t *testing.T) {
	ci.Parallel(t)

	m := &TaskGroupMetrics{Port: "http", Include: []string{"a"}}
	m.Canonicalize()
	must.Eq(t, "/metrics", m.Path)
	must.Eq(t, "prometheus", m.Format)

	var nilM *TaskGroupMetrics
	nilM.Canonicalize()
}

func TestTaskGroup_Copy_Metrics(t *testing.T) {
	ci.Parallel(t)

	tg := &TaskGroup{Name: "g", Metrics: &TaskGroupMetrics{
		Port: "http", Path: "/m", Format: "json", Interval: 5 * time.Second, Include: []string{"a", "b"},
	}}
	cp := tg.Copy()
	must.Eq(t, tg.Metrics, cp.Metrics)
	must.NotEq(t, tg.Metrics, nil)
	if cp.Metrics == tg.Metrics {
		t.Fatal("Metrics pointer is shared")
	}

	cp.Metrics.Include[0] = "changed"
	must.Eq(t, "a", tg.Metrics.Include[0])

	must.Nil(t, (&TaskGroup{Name: "g"}).Copy().Metrics)
}

func TestTaskGroupDiff_Metrics(t *testing.T) {
	ci.Parallel(t)

	old := &TaskGroup{Name: "g", Metrics: &TaskGroupMetrics{Port: "http", Include: []string{"a"}}}
	updated := &TaskGroup{Name: "g", Metrics: &TaskGroupMetrics{Port: "http", Include: []string{"a", "b"}}}

	d, err := old.Diff(updated, false)
	must.NoError(t, err)

	var metrics *ObjectDiff
	for _, o := range d.Objects {
		if o.Name == "Metrics" {
			metrics = o
		}
	}
	must.NotNil(t, metrics)
	must.Eq(t, DiffTypeEdited, metrics.Type)
	must.Len(t, 0, metrics.Fields)
	must.Len(t, 1, metrics.Objects)
	include := metrics.Objects[0]
	must.Eq(t, "Include", include.Name)
	must.Eq(t, DiffTypeAdded, include.Type)
	must.Len(t, 1, include.Fields)
	must.Eq(t, "b", include.Fields[0].New)

	// A block added to a group without one.
	d, err = (&TaskGroup{Name: "g"}).Diff(updated, false)
	must.NoError(t, err)
	var added *ObjectDiff
	for _, o := range d.Objects {
		if o.Name == "Metrics" {
			added = o
		}
	}
	must.NotNil(t, added)
	must.Eq(t, DiffTypeAdded, added.Type)

	// Equal blocks give no object.
	d, err = old.Diff(old.Copy(), false)
	must.NoError(t, err)
	for _, o := range d.Objects {
		must.NotEq(t, "Metrics", o.Name)
	}
}
