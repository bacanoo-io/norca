// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestTasksUpdated_connectServiceUpdated(t *testing.T) {
	ci.Parallel(t)

	servicesA := []*Service{{
		Name:      "service1",
		PortLabel: "1111",
		Connect: &ConsulConnect{
			SidecarService: &ConsulSidecarService{
				Tags: []string{"a"},
			},
		},
	}}

	t.Run("service not updated", func(t *testing.T) {
		servicesB := []*Service{{
			Name: "service0",
		}, {
			Name:      "service1",
			PortLabel: "1111",
			Connect: &ConsulConnect{
				SidecarService: &ConsulSidecarService{
					Tags: []string{"a"},
				},
			},
		}, {
			Name: "service2",
		}}
		updated := connectServiceUpdated(servicesA, servicesB).Modified
		must.False(t, updated)
	})

	t.Run("service connect tags updated", func(t *testing.T) {
		servicesB := []*Service{{
			Name: "service0",
		}, {
			Name:      "service1",
			PortLabel: "1111",
			Connect: &ConsulConnect{
				SidecarService: &ConsulSidecarService{
					Tags: []string{"b"}, // in-place update
				},
			},
		}}
		updated := connectServiceUpdated(servicesA, servicesB).Modified
		must.False(t, updated)
	})

	t.Run("service connect port updated", func(t *testing.T) {
		servicesB := []*Service{{
			Name: "service0",
		}, {
			Name:      "service1",
			PortLabel: "1111",
			Connect: &ConsulConnect{
				SidecarService: &ConsulSidecarService{
					Tags: []string{"a"},
					Port: "2222", // destructive update
				},
			},
		}}
		updated := connectServiceUpdated(servicesA, servicesB).Modified
		must.True(t, updated)
	})

	t.Run("service port label updated", func(t *testing.T) {
		servicesB := []*Service{{
			Name: "service0",
		}, {
			Name:      "service1",
			PortLabel: "1112", // destructive update
			Connect: &ConsulConnect{
				SidecarService: &ConsulSidecarService{
					Tags: []string{"1"},
				},
			},
		}}
		updated := connectServiceUpdated(servicesA, servicesB).Modified
		must.True(t, updated)
	})
}

func TestNetworkUpdated(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		a       []*NetworkResource
		b       []*NetworkResource
		updated bool
	}{
		{
			name: "mode updated",
			a: []*NetworkResource{
				{Mode: "host"},
			},
			b: []*NetworkResource{
				{Mode: "bridge"},
			},
			updated: true,
		},
		{
			name: "host_network updated",
			a: []*NetworkResource{
				{DynamicPorts: []Port{
					{Label: "http", To: 8080},
				}},
			},
			b: []*NetworkResource{
				{DynamicPorts: []Port{
					{Label: "http", To: 8080, HostNetwork: "public"},
				}},
			},
			updated: true,
		},
		{
			name: "port.To updated",
			a: []*NetworkResource{
				{DynamicPorts: []Port{
					{Label: "http", To: 8080},
				}},
			},
			b: []*NetworkResource{
				{DynamicPorts: []Port{
					{Label: "http", To: 8088},
				}},
			},
			updated: true,
		},
		{
			name: "hostname updated",
			a: []*NetworkResource{
				{Hostname: "foo"},
			},
			b: []*NetworkResource{
				{Hostname: "bar"},
			},
			updated: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.updated, networkUpdated(tc.a, tc.b).Modified)
		})
	}
}

func TestUtil_connectUpdated(t *testing.T) {
	ci.Parallel(t)

	t.Run("both nil", func(t *testing.T) {
		must.False(t, connectUpdated(nil, nil).Modified)
	})

	t.Run("one nil", func(t *testing.T) {
		must.True(t, connectUpdated(nil, new(ConsulConnect)).Modified)
	})

	t.Run("native differ", func(t *testing.T) {
		a := &ConsulConnect{Native: true}
		b := &ConsulConnect{Native: false}
		must.True(t, connectUpdated(a, b).Modified)
	})

	t.Run("gateway differ", func(t *testing.T) {
		a := &ConsulConnect{Gateway: &ConsulGateway{
			Ingress: new(ConsulIngressConfigEntry),
		}}
		b := &ConsulConnect{Gateway: &ConsulGateway{
			Terminating: new(ConsulTerminatingConfigEntry),
		}}
		must.True(t, connectUpdated(a, b).Modified)
	})

	t.Run("sidecar task differ", func(t *testing.T) {
		a := &ConsulConnect{SidecarTask: &SidecarTask{
			Driver: "exec",
		}}
		b := &ConsulConnect{SidecarTask: &SidecarTask{
			Driver: "docker",
		}}
		must.True(t, connectUpdated(a, b).Modified)
	})

	t.Run("sidecar service differ", func(t *testing.T) {
		a := &ConsulConnect{SidecarService: &ConsulSidecarService{
			Port: "1111",
		}}
		b := &ConsulConnect{SidecarService: &ConsulSidecarService{
			Port: "2222",
		}}
		must.True(t, connectUpdated(a, b).Modified)
	})

	t.Run("same", func(t *testing.T) {
		a := new(ConsulConnect)
		b := new(ConsulConnect)
		must.False(t, connectUpdated(a, b).Modified)
	})
}

func TestUtil_connectSidecarServiceUpdated(t *testing.T) {
	ci.Parallel(t)

	t.Run("both nil", func(t *testing.T) {
		require.False(t, connectSidecarServiceUpdated(nil, nil).Modified)
	})

	t.Run("one nil", func(t *testing.T) {
		require.True(t, connectSidecarServiceUpdated(nil, new(ConsulSidecarService)).Modified)
	})

	t.Run("ports differ", func(t *testing.T) {
		a := &ConsulSidecarService{Port: "1111"}
		b := &ConsulSidecarService{Port: "2222"}
		require.True(t, connectSidecarServiceUpdated(a, b).Modified)
	})

	t.Run("same", func(t *testing.T) {
		a := &ConsulSidecarService{Port: "1111"}
		b := &ConsulSidecarService{Port: "1111"}
		require.False(t, connectSidecarServiceUpdated(a, b).Modified)
	})
}
