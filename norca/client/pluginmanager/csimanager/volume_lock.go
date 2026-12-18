// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csimanager

import "sync"

// volumeLocks serializes the node operations on each volume: staging and
// publishing for one allocation, unpublishing and unstaging for another, and
// expanding, never run at the same time for one volume. Otherwise an unmount
// could unstage a volume that a mount running beside it has just staged, and
// the node plugin would get several requests for one volume at once. Other
// volumes are not held up.
type volumeLocks struct {
	mu    sync.Mutex
	locks map[VolumeID]*volumeLock
}

type volumeLock struct {
	sync.Mutex
	users int // holders and waiters, so an unused lock is dropped
}

func newVolumeLocks() *volumeLocks {
	return &volumeLocks{locks: make(map[VolumeID]*volumeLock)}
}

// lock locks the volume and returns the function that unlocks it.
func (l *volumeLocks) lock(vol VolumeID) (unlock func()) {
	l.mu.Lock()
	vl, ok := l.locks[vol]
	if !ok {
		vl = &volumeLock{}
		l.locks[vol] = vl
	}
	vl.users++
	l.mu.Unlock()

	vl.Lock()
	return func() {
		vl.Unlock()
		l.mu.Lock()
		vl.users--
		if vl.users == 0 {
			delete(l.locks, vol)
		}
		l.mu.Unlock()
	}
}
