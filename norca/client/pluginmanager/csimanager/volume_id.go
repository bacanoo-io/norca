// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csimanager

import (
	"path/filepath"

	"github.com/bacanoo-io/norca/norca/helper/escapingfs"
)

// VolumeID names a CSI volume on a client. A volume ID is unique only within
// its namespace: two namespaces may each have a volume of the same ID, and
// both may be used on one client. So the staging and target paths of a
// volume, and the usage the client tracks for it, are kept by namespace and
// ID together.
type VolumeID struct {
	Namespace string
	ID        string
}

// NewVolumeID returns the name of the volume id in namespace ns.
func NewVolumeID(ns, id string) VolumeID {
	return VolumeID{Namespace: ns, ID: id}
}

func (v VolumeID) String() string {
	return v.Namespace + "/" + v.ID
}

// pathSegments returns the path elements of the volume under the staging or
// the per-allocation directory: <namespace>/<volume ID>. They are always two
// elements, also for an ID with slashes, so that no volume has the directory
// of another one, nor one inside or outside of it.
func (v VolumeID) pathSegments() string {
	return filepath.Join(escapingfs.PathElement(v.Namespace), escapingfs.PathElement(v.ID))
}
