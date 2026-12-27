// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csimanager

import (
	"context"
	"fmt"
	"sync"
)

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
	held  chan struct{} // has an entry while the volume is locked
	users int           // holders and waiters, so an unused lock is dropped
}

func newVolumeLocks() *volumeLocks {
	return &volumeLocks{locks: make(map[VolumeID]*volumeLock)}
}

// lock locks the volume and returns the function that unlocks it. When the
// context ends first, it returns the error of the context.
func (l *volumeLocks) lock(ctx context.Context, vol VolumeID) (unlock func(), err error) {
	l.mu.Lock()
	vl, ok := l.locks[vol]
	if !ok {
		vl = &volumeLock{held: make(chan struct{}, 1)}
		l.locks[vol] = vl
	}
	vl.users++
	l.mu.Unlock()

	leave := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		vl.users--
		if vl.users == 0 {
			delete(l.locks, vol)
		}
	}
	unlock = func() {
		<-vl.held
		leave()
	}

	select {
	case vl.held <- struct{}{}:
		// both can be ready, and nothing may begin for a caller that has gone
		if ctx.Err() == nil {
			return unlock, nil
		}
		unlock()
	case <-ctx.Done():
		leave()
	}
	return nil, fmt.Errorf("another operation on volume %q has not ended: %w", vol.ID, ctx.Err())
}
