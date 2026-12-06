// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import "time"

// ServiceLookup is a service_lookup block of a task: the task waits at its
// start until the named service of the built-in catalog has Min healthy
// instances, and reads the addresses through ${service.<label>.*}.
//
//	service_lookup "sentinels" {
//	  service     = "cache-sentinel"
//	  datacenters = ["dc-1"]
//	  min         = 3
//	  timeout     = "5m"
//	}
type ServiceLookup struct {
	// Label is the label of the block; the references use it.
	Label string `hcl:"label,label"`

	// Service is the name of the service in the catalog.
	Service string `hcl:"service"`

	// Namespace of the service; empty is the namespace of the job.
	Namespace string `hcl:"namespace,optional" json:",omitempty"`

	// Datacenters limits the instances to these datacenters; empty is all
	// datacenters of the region.
	Datacenters []string `hcl:"datacenters,optional" json:",omitempty"`

	// Tag limits the instances to those carrying the tag.
	Tag string `hcl:"tag,optional" json:",omitempty"`

	// Min is the number of healthy instances to wait for (default 1).
	Min *int `hcl:"min,optional"`

	// Timeout is how long the task waits for Min instances (default 5m).
	Timeout *time.Duration `hcl:"timeout,optional"`

	// ExcludeSelf leaves out the instances of the task's own allocation.
	ExcludeSelf bool `mapstructure:"exclude_self" hcl:"exclude_self,optional" json:",omitempty"`

	// Scheme is put in front of every address ("redis://host:port").
	Scheme string `hcl:"scheme,optional" json:",omitempty"`

	// Port tells whether the addresses carry the port (default true).
	Port *bool `hcl:"port,optional"`

	// Separator joins the addresses of ${service.<label>.addresses}
	// (default ",").
	Separator *string `hcl:"separator,optional"`
}

// Canonicalize sets the defaults of the unset fields.
func (l *ServiceLookup) Canonicalize() {
	if l.Min == nil {
		l.Min = pointerOf(1)
	}
	if l.Timeout == nil {
		l.Timeout = pointerOf(5 * time.Minute)
	}
	if l.Port == nil {
		l.Port = pointerOf(true)
	}
	if l.Separator == nil {
		l.Separator = pointerOf(",")
	}
}
