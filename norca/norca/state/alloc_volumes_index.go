// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"

	"github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// allocCSIVolumeIndexer indexes an allocation by the CSI volumes that its task group
// asks for. The claims of a volume do not have all of them: an allocation claims its
// volumes when it starts on its client.
type allocCSIVolumeIndexer struct{}

// FromObject implements memdb.MultiIndexer.
func (allocCSIVolumeIndexer) FromObject(raw any) (bool, [][]byte, error) {
	alloc, ok := raw.(*structs.Allocation)
	if !ok {
		return false, nil, fmt.Errorf("wrong type, got %T should be Allocation", raw)
	}
	if alloc.Job == nil {
		return false, nil, nil
	}
	tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil {
		return false, nil, nil
	}
	var keys [][]byte
	for _, req := range tg.Volumes {
		if req.Type == structs.VolumeTypeCSI {
			keys = append(keys, csiVolumeKey(alloc.Namespace, req.VolumeID(alloc.Name)))
		}
	}
	return len(keys) > 0, keys, nil
}

// FromArgs implements memdb.Indexer: the namespace and the ID of the volume.
func (allocCSIVolumeIndexer) FromArgs(args ...any) ([]byte, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("must provide a namespace and a volume ID")
	}
	namespace, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("argument must be a string: %#v", args[0])
	}
	volumeID, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf("argument must be a string: %#v", args[1])
	}
	return csiVolumeKey(namespace, volumeID), nil
}

func csiVolumeKey(namespace, volumeID string) []byte {
	return []byte(namespace + "\x00" + volumeID + "\x00")
}

// AllocsByCSIVolume returns the allocations whose task group asks for the CSI volume,
// also those that have no claim on it and those that ended.
func (s *StateStore) AllocsByCSIVolume(ws memdb.WatchSet, namespace, volumeID string) ([]*structs.Allocation, error) {
	iter, err := s.db.ReadTxn().Get(TableAllocs, indexCSIVolume, namespace, volumeID)
	if err != nil {
		return nil, fmt.Errorf("alloc lookup by volume failed: %w", err)
	}
	ws.Add(iter.WatchCh())

	var out []*structs.Allocation
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		out = append(out, raw.(*structs.Allocation))
	}
	return out, nil
}

// CSIVolumesClaimedBy returns the CSI volumes that have a claim of the allocation, also
// one that is being released. It looks only at the volumes that the task group asks for,
// and watches each of them.
func (s *StateStore) CSIVolumesClaimedBy(ws memdb.WatchSet, alloc *structs.Allocation) ([]*structs.CSIVolume, error) {
	if alloc.Job == nil {
		return nil, nil
	}
	tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil {
		return nil, nil
	}
	var out []*structs.CSIVolume
	txn := s.db.ReadTxn()
	for _, req := range tg.Volumes {
		if req.Type != structs.VolumeTypeCSI {
			continue
		}
		watchCh, raw, err := txn.FirstWatch(tableCSIVolumes, "id", alloc.Namespace, req.VolumeID(alloc.Name))
		if err != nil {
			return nil, fmt.Errorf("volume lookup failed: %w", err)
		}
		ws.Add(watchCh)
		if raw == nil {
			continue
		}
		vol := raw.(*structs.CSIVolume)
		_, reads := vol.ReadAllocs[alloc.ID]
		_, writes := vol.WriteAllocs[alloc.ID]
		if reads || writes {
			out = append(out, vol)
		}
	}
	return out, nil
}
