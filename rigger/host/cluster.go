// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package host

import "context"

// ClusterInfo holds the facts of the cluster that an evaluation needs: the
// rigger.region fact and the version for the required_version of a stack
// (design 4.2, 4.4). It has no features: the servers check the requires
// block of a module (norca, features) in the dry run of every plan and in
// the apply, against their own features (decided 2026-12-01).
type ClusterInfo struct {
	// Version is the version of Norca, in semver.
	Version string `json:"version"`
	// Region is the region the host installs into.
	Region string `json:"region"`
}

// Cluster reports the facts of the cluster.
//
// Embedded in a server, the facts come from the leader, so that a lagging
// state can't change the result of an evaluation (design 12.7).
type Cluster interface {
	// Info returns the facts of the cluster.
	Info(ctx context.Context) (ClusterInfo, error)
	// Namespaces returns the names of the namespaces of the region.
	Namespaces(ctx context.Context) ([]string, error)
}
