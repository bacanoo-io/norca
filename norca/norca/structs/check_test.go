// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestChecks_NomadCheckID(t *testing.T) {
	ci.Parallel(t)

	orig := ServiceCheck{
		Name:        "c1",
		Type:        "http",
		Path:        "/health",
		Protocol:    "https",
		PortLabel:   "web",
		AddressMode: "host",
		Interval:    1 * time.Minute,
		Timeout:     10 * time.Second,
		Method:      "GET",
		TaskName:    "t1",
		OnUpdate:    OnUpdateIgnore,
	}

	service := &Service{Name: "api", PortLabel: "web", TaskName: "t1"}

	different := func(a, b ServiceCheck) bool {
		idA := NomadCheckID("id", "group", service, &a)
		idB := NomadCheckID("id", "group", service, &b)
		return idA != idB
	}

	t.Run("same", func(t *testing.T) {
		c := orig
		must.False(t, different(orig, c))
	})

	t.Run("different name", func(t *testing.T) {
		c := orig
		c.Name = "c2"
		must.True(t, different(orig, c))
	})

	t.Run("different type", func(t *testing.T) {
		c := orig
		c.Type = "tcp"
		must.True(t, different(orig, c))
	})

	t.Run("different path", func(t *testing.T) {
		c := orig
		c.Path = "/metrics"
		must.True(t, different(orig, c))
	})

	t.Run("different protocol", func(t *testing.T) {
		c := orig
		c.Protocol = "http"
		must.True(t, different(orig, c))
	})

	t.Run("different port label", func(t *testing.T) {
		c := orig
		c.PortLabel = "ingress"
		must.True(t, different(orig, c))
	})

	t.Run("different address mode", func(t *testing.T) {
		c := orig
		c.AddressMode = "bridge"
		must.True(t, different(orig, c))
	})

	t.Run("different interval", func(t *testing.T) {
		c := orig
		c.Interval = 1 * time.Second
		must.True(t, different(orig, c))
	})

	t.Run("different timeout", func(t *testing.T) {
		c := orig
		c.Timeout = 5 * time.Second
		must.True(t, different(orig, c))
	})

	t.Run("different method", func(t *testing.T) {
		c := orig
		c.Method = "POST"
		must.True(t, different(orig, c))
	})

	t.Run("different task", func(t *testing.T) {
		c := orig
		c.TaskName = "task2"
		must.True(t, different(orig, c))
	})

	t.Run("different on update", func(t *testing.T) {
		c := orig
		c.OnUpdate = "checks"
		must.True(t, different(orig, c))
	})

	// the check is the same in all of these
	for name, other := range map[string]*Service{
		"different service":              {Name: "admin", PortLabel: "web", TaskName: "t1"},
		"different port of the service":  {Name: "api", PortLabel: "admin", TaskName: "t1"},
		"service of another task":        {Name: "api", PortLabel: "web", TaskName: "t2"},
		"same letters in another field":  {Name: "ap", PortLabel: "iweb", TaskName: "t1"},
		"same letters, no port at all":   {Name: "apiweb", TaskName: "t1"},
		"same letters in the task field": {Name: "pi", PortLabel: "web", TaskName: "t1a"},
	} {
		t.Run(name, func(t *testing.T) {
			must.NotEq(t, NomadCheckID("id", "group", service, &orig), NomadCheckID("id", "group", other, &orig))
		})
	}
}
