// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csimanager

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/bacanoo-io/norca/norca/helper/escapingfs"
)

// ClaimsDirName is the directory of the volumeClaims of a plugin.
const ClaimsDirName = "claims"

// volumeClaims says which allocations of the node use the volumes of a plugin. A volume is
// staged once for each usage (UsageOptions.ToFS) and unstaged when no claim of that usage is
// left. The mount options are no part of it: the staging directory is the same for all.
//
// A claim is a file with the external ID of the volume, beside the mounts of the plugin:
//
//	claims/<namespace>/<volume ID>/<usage>/<alloc ID>
//
// So the claims last as long as the mounts do, also when the client is restarted or the
// plugin gets a new allocation. The caller holds the lock of the volume.
type volumeClaims struct {
	root string
}

func (c volumeClaims) dir(vol VolumeID, usage *UsageOptions) string {
	return filepath.Join(c.root, vol.pathSegments(), usage.ToFS())
}

// add claims the volume for the allocation. It may be repeated.
func (c volumeClaims) add(allocID string, vol VolumeID, usage *UsageOptions, remoteID string) error {
	dir := c.dir(vol, usage)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, allocID), []byte(remoteID), 0o600)
}

// remove takes the claim of the allocation back, if there is one, and returns whether none
// is left for this usage of the volume. After an error the volume may be in use.
func (c volumeClaims) remove(allocID string, vol VolumeID, usage *UsageOptions) (last bool, err error) {
	dir := c.dir(vol, usage)
	if err := os.Remove(filepath.Join(dir, allocID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	left, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if len(left) > 0 {
		return false, nil
	}
	_ = os.Remove(dir)
	_ = os.Remove(filepath.Dir(dir)) // stays while the volume has another usage
	return true, nil
}

// volumeClaim is one usage of a volume, with one of the allocations that claim it.
type volumeClaim struct {
	vol      VolumeID
	usage    string // UsageOptions.ToFS
	allocID  string
	remoteID string
}

// list returns one claim for each usage of each volume, in a stable order. It needs no lock.
func (c volumeClaims) list() ([]volumeClaim, error) {
	var out []volumeClaim
	err := filepath.WalkDir(c.root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // taken back meanwhile
		}
		if err != nil || entry.IsDir() {
			return err
		}
		claim, ok, err := c.read(path)
		if err != nil || !ok {
			return err
		}
		out = append(out, claim)
		return fs.SkipDir // the other allocations with this usage
	})
	return out, err
}

func (c volumeClaims) read(path string) (claim volumeClaim, ok bool, err error) {
	remoteID, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(remoteID) == 0 {
		return claim, false, nil // taken back meanwhile, or just being made
	}
	if err != nil {
		return claim, false, err
	}
	rel, err := filepath.Rel(c.root, path)
	if err != nil {
		return claim, false, err
	}
	elements := strings.Split(rel, string(filepath.Separator))
	if len(elements) != 4 {
		return claim, false, nil
	}
	namespace, err := escapingfs.FromPathElement(elements[0])
	if err != nil {
		return claim, false, err
	}
	id, err := escapingfs.FromPathElement(elements[1])
	if err != nil {
		return claim, false, err
	}
	return volumeClaim{
		vol:      NewVolumeID(namespace, id),
		usage:    elements[2],
		allocID:  elements[3],
		remoteID: string(remoteID),
	}, true, nil
}
