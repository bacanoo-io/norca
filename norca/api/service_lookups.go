// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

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

// AddServiceLookup adds the lookup to the task and returns its label. The
// label is generated from the content: "svc-" and the first 6 hex characters
// of the SHA-256 of the canonical JSON of the canonicalized lookup without its
// label, so the same lookup always gets the same label and is added once. If
// the task already has an equal lookup (whatever its label), nothing is added
// and the label of that lookup is returned. The caller's lookup is not
// modified; a canonicalized copy is stored.
//
// Two different lookups of one task getting the same 6 hex characters is
// assumed not to happen (about 1 in 16 million per pair).
func (t *Task) AddServiceLookup(l *ServiceLookup) string {
	data := l.canonicalJSON()
	for _, existing := range t.ServiceLookups {
		if existing != nil && bytes.Equal(existing.canonicalJSON(), data) {
			return existing.Label
		}
	}

	c := *l
	c.Datacenters = append([]string(nil), l.Datacenters...)
	c.Canonicalize()
	sum := sha256.Sum256(data)
	c.Label = "svc-" + hex.EncodeToString(sum[:])[:6]
	t.ServiceLookups = append(t.ServiceLookups, &c)
	return c.Label
}

// canonicalJSON is the JSON of a canonicalized copy without the label.
func (l *ServiceLookup) canonicalJSON() []byte {
	c := *l
	c.Datacenters = append([]string(nil), l.Datacenters...)
	c.Label = ""
	c.Canonicalize()
	// Marshaling a struct of plain values cannot fail.
	data, _ := json.Marshal(&c)
	return data
}
