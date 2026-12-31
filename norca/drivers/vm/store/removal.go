// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// removal is a disk that left its place, and is being deleted in tmp/. A large file
// takes its time, and its space counts until it is gone.
type removal struct {
	owner string
	pool  *pool
	path  string
	size  int64

	// These need Store.mu.
	isMoved bool // until then the disk counts at its place
	runs    bool
	done    chan struct{} // closed when it does not run any more
	err     error         // of the last time
}

// RemoveRootDisk deletes the root disk of a VM. It is no error if there is none.
// The VM must not run any more. The image stays in the cache.
//
// After an error the disk can still be there, for example if its pool does not
// answer. Its space stays taken. The next call tries it again.
func (s *Store) RemoveRootDisk(owner string) error {
	if err := checkOwner(owner); err != nil {
		return err
	}
	if err := s.removeRootDisk(owner); err != nil {
		return fmt.Errorf("removing the root disk of %s: %w", owner, err)
	}
	return nil
}

func (s *Store) removeRootDisk(owner string) error {
	if err := s.awaitGivenUp(s.ctx, owner); err != nil {
		return err
	}
	err := s.takeAwayOf(owner)
	errs := []error{err}

	// This one, and what is left of older ones.
	s.mu.Lock()
	var all []*removal
	for r := range s.removals {
		if r.owner == owner {
			all = append(all, r)
			if !s.closed {
				s.beginRemoval(r)
			}
		}
	}
	s.mu.Unlock()
	if isSilent(err) {
		return err
	}
	for _, r := range all {
		err := s.await(s.ctx, r.pool, r.done)
		if err == nil {
			s.mu.Lock()
			err = r.pool.ifFull(r.err)
			s.mu.Unlock()
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// takeAwayOf takes the disk of an owner away, if there is one.
func (s *Store) takeAwayOf(owner string) error {
	s.mu.Lock()
	err := s.canTakeAway(owner)
	there := s.diskOf(owner)
	var away []*pool
	for _, p := range s.pools {
		if s.away(p) != nil {
			away = append(away, p)
		}
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}

	// It can be in a pool that nobody could read the last time.
	var errs []error
	for _, p := range away {
		if there == nil {
			errs = append(errs, s.refresh(s.ctx, p))
			s.mu.Lock()
			there = s.diskOf(owner)
			s.mu.Unlock()
		}
	}
	if there == nil {
		return errors.Join(errs...)
	}
	_, err = s.takeAway(there)
	return err
}

// canTakeAway needs s.mu.
func (s *Store) canTakeAway(owner string) error {
	switch {
	case s.closed:
		return errClosed
	case s.making[owner] != nil:
		return errors.New("it is being made")
	}
	return nil
}

// takeAway moves a disk to tmp/. So it loses its place as a whole, and one
// that is half deleted is never taken for a disk, also if the agent ends then.
//
// If the pool is silent, nobody knows if the disk was moved. Then there is a removal
// too, and an error.
func (s *Store) takeAway(d *disk) (*removal, error) {
	// It makes no directory for it: that can fail in a full pool, and then nobody
	// could make space.
	r := &removal{owner: d.owner, pool: d.pool, path: s.tmpName(d.pool, "gone"), size: d.size, done: make(chan struct{})}
	close(r.done)
	s.mu.Lock()
	s.removals[r] = struct{}{}
	s.mu.Unlock()
	err := s.turn(context.Background(), d.pool, func() error {
		place := filepath.Join(d.pool.dir(vmsDir), d.owner)
		err := os.Rename(place, r.path)
		if _, statErr := os.Lstat(place); errors.Is(statErr, fs.ErrNotExist) {
			return nil // also if somebody else deleted it
		}
		return d.pool.ifFull(err)
	}, func() { r.isMoved = true })
	if err != nil && !isSilent(err) {
		s.mu.Lock()
		delete(s.removals, r)
		s.mu.Unlock()
		return nil, err
	}
	return r, err
}

// beginRemoval deletes a disk that was moved, in the background. It needs s.mu.
func (s *Store) beginRemoval(r *removal) {
	if r.runs {
		return
	}
	r.runs, r.done = true, make(chan struct{})
	s.goOn(func() { s.runRemoval(r) }, r.pool)
}

func (s *Store) runRemoval(r *removal) {
	r.pool.settle() // it can still be on its way
	stepErr := s.sys.step("disk-gone")
	err := os.RemoveAll(r.path)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.removals, r)
	}
	r.runs, r.err = false, errors.Join(stepErr, err)
	close(r.done)
}

// takeBack removes a disk whose caller does not know that it is there. The caller is
// the work that made it, and waits as long as it takes.
func (s *Store) takeBack(owner string, d *newDisk) {
	for {
		r, err := s.takeAway(&disk{pool: d.pool, owner: owner, size: d.size})
		if r != nil {
			s.mu.Lock()
			s.beginRemoval(r)
			done := r.done
			s.mu.Unlock()
			<-done
		}
		if !isSilent(err) {
			if err != nil {
				s.log.Warn("a disk that no VM uses stays", "pool", d.pool.name, "owner", owner, "error", err)
			}
			return
		}
		if _, err := os.Lstat(filepath.Join(d.pool.dir(vmsDir), owner)); err != nil {
			return // it was moved after all
		}
	}
}
