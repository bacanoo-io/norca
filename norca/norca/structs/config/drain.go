// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import "github.com/bacanoo-io/norca/norca/helper/pointer"

// DrainConfig describes a Node's drain behavior on graceful shutdown.
type DrainConfig struct {
	// Deadline is the duration after the drain starts when client will stop
	// waiting for allocations to stop.
	Deadline *string `hcl:"deadline"`

	// IgnoreSystemJobs allows systems jobs to remain on the node even though it
	// has been marked for draining.
	IgnoreSystemJobs *bool `hcl:"ignore_system_jobs"`

	// Force causes the drain to stop all the allocations immediately, ignoring
	// their jobs' migrate blocks.
	Force *bool `hcl:"force"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

func (d *DrainConfig) Copy() *DrainConfig {
	if d == nil {
		return nil
	}

	nd := new(DrainConfig)
	*nd = *d
	nd.Deadline = pointer.Copy(d.Deadline)
	nd.IgnoreSystemJobs = pointer.Copy(d.IgnoreSystemJobs)
	nd.Force = pointer.Copy(d.Force)
	return nd
}

func (d *DrainConfig) Merge(o *DrainConfig) *DrainConfig {
	switch {
	case d == nil:
		return o.Copy()
	case o == nil:
		return d.Copy()
	default:
		nd := d.Copy()
		nd.Deadline = pointer.Merge(d.Deadline, o.Deadline)
		nd.IgnoreSystemJobs = pointer.Merge(d.IgnoreSystemJobs, o.IgnoreSystemJobs)
		nd.Force = pointer.Merge(d.Force, o.Force)
		return nd
	}
}
