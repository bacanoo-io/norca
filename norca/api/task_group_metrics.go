// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import "time"

// TaskGroupMetrics declares the application values the client reads from an
// endpoint of the group's allocations: the address of the port label, the
// host address of the port or, for a bridge or CNI network, the address of
// the allocation.
type TaskGroupMetrics struct {
	Port     string         `hcl:"port,optional"`
	Path     *string        `hcl:"path,optional"`
	Format   *string        `hcl:"format,optional"`
	Interval *time.Duration `hcl:"interval,optional"`
	Include  []string       `hcl:"include,optional"`
}

// Canonicalize sets the defaults: path "/metrics" and format "prometheus".
func (m *TaskGroupMetrics) Canonicalize() {
	if m == nil {
		return
	}
	if m.Path == nil {
		m.Path = pointerOf("/metrics")
	}
	if m.Format == nil {
		m.Format = pointerOf("prometheus")
	}
}
