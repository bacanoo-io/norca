// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestTasksUpdated_MTLSProxy(t *testing.T) {
	ci.Parallel(t)

	j1 := mock.Job()
	j1.TaskGroups[0].Services = []*structs.Service{{
		Name: "api", PortLabel: "8080", Provider: structs.ServiceProviderNomad,
		MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeSidecar, Upstreams: []*structs.ServiceMTLSUpstream{
			{Name: "db", Service: "postgres", LocalPort: 5432},
		}},
	}}
	name := j1.TaskGroups[0].Name

	j2 := j1.Copy()
	must.False(t, structs.TasksUpdated(j1, j2, name).Modified)

	// the port label is part of the Envoy configuration of the start
	j2.TaskGroups[0].Services[0].PortLabel = "9090"
	must.True(t, structs.TasksUpdated(j1, j2, name).Modified)

	// tags of the service are an in-place update
	j3 := j1.Copy()
	j3.TaskGroups[0].Services[0].Tags = []string{"v2"}
	must.False(t, structs.TasksUpdated(j1, j3, name).Modified)
}

// TestTasksUpdated_MTLSUpstreamsInPlace checks that a change of only the
// upstreams of a sidecar mode mtls service is an in-place update, and that the
// other changes of the sidecar stay destructive.
func TestTasksUpdated_MTLSUpstreamsInPlace(t *testing.T) {
	ci.Parallel(t)

	jobWith := func(edit func(m *structs.ServiceMTLS)) *structs.Job {
		j := mock.Job()
		m := &structs.ServiceMTLS{Mode: structs.MTLSModeSidecar, Upstreams: []*structs.ServiceMTLSUpstream{
			{Name: "db", Service: "postgres", LocalPort: 5432},
		}}
		if edit != nil {
			edit(m)
		}
		j.TaskGroups[0].Services = []*structs.Service{{
			Name: "api", PortLabel: "http", Provider: structs.ServiceProviderNomad, MTLS: m,
		}}
		return j
	}
	name := mock.Job().TaskGroups[0].Name
	base := jobWith(nil)

	inPlace := jobWith(func(m *structs.ServiceMTLS) {
		m.Upstreams[0].LocalPort = 5433
		m.Upstreams = append(m.Upstreams, &structs.ServiceMTLSUpstream{Name: "cache", Service: "redis", LocalPort: 6379})
	})
	c := structs.TasksUpdated(base, inPlace, name)
	must.False(t, c.Modified, must.Sprint(c))
	must.False(t, structs.TasksUpdated(inPlace, base, name).Modified)

	mode := jobWith(func(m *structs.ServiceMTLS) { m.Mode = structs.MTLSModeApp; m.Upstreams = nil })
	must.True(t, structs.TasksUpdated(base, mode, name).Modified)
	changeOn := jobWith(func(m *structs.ServiceMTLS) { m.ChangeOn = structs.MTLSChangeOnBundle })
	must.True(t, structs.TasksUpdated(base, changeOn, name).Modified)
}
