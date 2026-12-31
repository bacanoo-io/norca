// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bacanoo-io/norca/norca/lib/file"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	rootName   = "root"
	recordName = "disk.json"
)

// diskRecord is the file beside a disk. It says what the disk is, also when all
// else that knew it is lost.
type diskRecord struct {
	VM     string `json:"vm"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`

	// Shared says that the disk is a layer above the file Base, and is nothing
	// without it.
	Shared bool   `json:"shared"`
	Base   string `json:"base,omitempty"`

	sum string // Digest without its prefix
}

func readRecord(dir string) (*diskRecord, error) {
	text, err := os.ReadFile(filepath.Join(dir, recordName))
	if err != nil {
		return nil, err
	}
	var r diskRecord
	if err := json.Unmarshal(text, &r); err != nil {
		return nil, fmt.Errorf("reading %s: %w", recordName, err)
	}
	if r.sum, err = parseDigest(r.Digest); err != nil {
		return nil, fmt.Errorf("reading %s: %w", recordName, err)
	}
	if r.Size <= 0 {
		return nil, fmt.Errorf("reading %s: the disk has no size", recordName)
	}
	return &r, nil
}

// newDisk is a disk that is not complete yet. Its space is taken, and its image is
// held.
type newDisk struct {
	pool   *pool
	digest string
	size   int64

	// done is closed when all is over, and then made or err is set.
	done chan struct{}
	made RootDisk
	err  error

	// These need s.mu.
	counts  bool // its space is taken, and it is not at its place yet
	givenUp bool // nobody waits for it any more
}

// RootDisk is where the root disk of a VM is.
type RootDisk struct {
	Path string

	// Base is the image in the cache if the disk is only a layer above it, and empty if
	// the disk needs no other file. The VM has to read both. The image stays as long as
	// the disk.
	Base string
}

// NewRootDisk makes the root disk of a VM from an image that is in the cache.
// Without a name the pool is that of the cache. A VM has one root
// disk, and an old one has to be removed before.
//
// The file belongs to the agent, and only the agent can read it.
func (s *Store) NewRootDisk(ctx context.Context, owner, digest, pool string, size int64) (RootDisk, error) {
	if err := checkOwner(owner); err != nil {
		return RootDisk{}, err
	}
	sum, err := parseDigest(digest)
	if err != nil {
		return RootDisk{}, err
	}
	p, err := s.poolNamed(pool)
	if err != nil {
		return RootDisk{}, err
	}
	if size <= 0 {
		return RootDisk{}, errors.New("root_size has to be above 0")
	}
	end := s.keepHold(owner)
	made, err := s.newRootDisk(ctx, owner, &newDisk{pool: p, digest: sum, size: size, done: make(chan struct{})})
	end(err != nil) // a VM with a disk is destroyed at its end, and that calls Release
	if err != nil {
		return RootDisk{}, fmt.Errorf("the root disk of %s: %w", owner, p.ifFull(err))
	}
	return made, nil
}

func (s *Store) newRootDisk(ctx context.Context, owner string, d *newDisk) (RootDisk, error) {
	if err := s.awaitGivenUp(ctx, owner); err != nil {
		return RootDisk{}, err
	}
	// The work ends with ctx too, but it cannot leave a pool that hangs.
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	err := s.whenSpace(work, func(string) {}, func() error { return s.beginDisk(work, owner, d) })
	if err != nil {
		return RootDisk{}, err
	}

	err = s.await(work, d.pool, d.done)
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-d.done:
		return d.made, d.err
	default:
		d.givenUp = true
		return RootDisk{}, err
	}
}

// beginDisk takes the space for a disk, holds its image, and begins to make it.
func (s *Store) beginDisk(ctx context.Context, owner string, d *newDisk) error {
	if err := s.refresh(ctx, d.pool); err != nil {
		return err
	}
	// From now on its image does not go, also not to make room for it.
	if err := s.reserveOwner(owner, d); err != nil {
		return err
	}
	err := s.cached(ctx, d.digest)
	if err == nil {
		s.mu.Lock()
		if err = s.away(s.cache); err == nil && !s.has(d.digest) {
			// With another load it comes back.
			err = structs.NewRecoverableError(fmt.Errorf("the image %s%s is not in the image cache", digestPrefix, d.digest), true)
		}
		s.mu.Unlock()
	}
	if err == nil {
		err = s.admitDisk(ctx, d.pool, owner, d.size, func() {
			d.counts = true
			s.goOn(func() { s.runDisk(ctx, owner, s.imagePath(d.digest), d) }, d.pool, s.cache)
		})
	}
	if err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.making, owner)
	}
	return err
}

func (s *Store) reserveOwner(owner string, d *newDisk) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errClosed
	}
	if s.making[owner] != nil {
		return errors.New("it is being made already")
	}
	// Of a pool that was not there yet nobody knows it.
	if there := s.diskOf(owner); there != nil {
		return fmt.Errorf("the VM has a disk already, in the pool %q", there.pool.name)
	}
	s.making[owner] = d
	return nil
}

// runDisk makes a disk. If the pool hangs, it comes back when the pool answers, and
// cleans up then.
func (s *Store) runDisk(ctx context.Context, owner, image string, d *newDisk) {
	dir := s.tmpName(d.pool, "disk")
	place := filepath.Join(d.pool.dir(vmsDir), owner)
	made, err := s.makeDisk(ctx, d.pool, owner, image, dir, place,
		&diskRecord{VM: owner, Digest: digestPrefix + d.digest, Size: d.size})
	if err != nil && ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	s.removeTmp(d.pool, dir)

	s.mu.Lock()
	if err != nil || !d.givenUp {
		d.made, d.err = made, err
		s.endDisk(owner, d)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	// It is at its place, but its caller has left and does not know it.
	s.takeBack(owner, d)
	s.mu.Lock()
	defer s.mu.Unlock()
	d.err = context.Canceled
	s.endDisk(owner, d)
}

// endDisk needs s.mu.
func (s *Store) endDisk(owner string, d *newDisk) {
	if s.making[owner] == d {
		delete(s.making, owner)
	}
	if d.err == nil {
		delete(s.promises, owner) // the disk itself has the space now
	}
	close(d.done)
}

// makeDisk makes a directory with the disk and its record in tmp/, and moves it to
// its place as a whole.
func (s *Store) makeDisk(ctx context.Context, p *pool, owner, image, dir, place string, r *diskRecord) (_ RootDisk, err error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return RootDisk{}, err
	}
	if err := s.sys.step("disk-made"); err != nil {
		return RootDisk{}, err
	}

	name := rootName + "." + s.format.Name()
	if r.Shared, err = s.format.Clone(ctx, image, filepath.Join(dir, name), r.Size); err != nil {
		return RootDisk{}, err
	}
	if err := s.sys.step("disk-cloned"); err != nil {
		return RootDisk{}, err
	}

	if r.Shared {
		r.Base = image
	}
	text, err := json.Marshal(r)
	if err != nil {
		return RootDisk{}, err
	}
	if err := writeSynced(filepath.Join(dir, recordName), text); err != nil {
		return RootDisk{}, err
	}
	if err := errors.Join(os.Chmod(dir, passMode), file.SyncDir(dir)); err != nil {
		return RootDisk{}, err
	}
	if err := s.sys.step("disk-recorded"); err != nil {
		return RootDisk{}, err
	}

	if ctx.Err() != nil {
		return RootDisk{}, context.Cause(ctx)
	}
	// Not with ctx: this is over at once, or nobody knows if the disk has its place.
	d := s.beingMade(owner)
	err = s.turn(context.Background(), p, func() error { return os.Rename(dir, place) }, func() { d.counts = false })
	if isSilent(err) {
		p.settle()
		if _, statErr := os.Lstat(place); statErr == nil {
			s.takeBack(owner, d)
		}
	}
	if err != nil {
		return RootDisk{}, err
	}
	err = file.SyncDir(filepath.Dir(place))
	if err == nil {
		err = s.sys.step("disk-named")
	}
	if err != nil {
		// The caller learns no path, so nobody would remove the disk.
		s.takeBack(owner, d)
		return RootDisk{}, err
	}
	return RootDisk{Path: filepath.Join(place, name), Base: r.Base}, nil
}

func (s *Store) beingMade(owner string) *newDisk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.making[owner]
}

// awaitGivenUp waits for a disk whose caller has left. Its files can need a moment
// until they are gone.
func (s *Store) awaitGivenUp(ctx context.Context, owner string) error {
	for {
		s.mu.Lock()
		d := s.making[owner]
		givenUp := d != nil && d.givenUp
		s.mu.Unlock()
		if !givenUp {
			return nil
		}
		if err := s.await(ctx, d.pool, d.done); err != nil {
			return err
		}
	}
}

// diskOf returns the disk of an owner, as the store knows it. It needs s.mu.
func (s *Store) diskOf(owner string) *disk {
	for _, p := range s.pools {
		if p.files == nil {
			continue
		}
		for _, d := range p.files.disks {
			if d.owner == owner {
				return &d
			}
		}
	}
	return nil
}

// Strays returns the paths of all in the places of disks whose owner is not known.
// It deletes nothing: only an operator can say if it is needed. A pool that cannot
// be read is left out, see Space.
func (s *Store) Strays(known func(owner string) bool) []string {
	var strays []string
	for _, p := range s.pools {
		var entries []os.DirEntry
		err := s.turn(s.ctx, p, func() (err error) {
			entries, err = os.ReadDir(p.dir(vmsDir))
			return err
		}, func() {})
		if err != nil {
			s.log.Warn("cannot look for disks without a VM", "pool", p.name, "error", err)
			continue
		}
		for _, e := range entries {
			if !known(e.Name()) {
				strays = append(strays, filepath.Join(p.dir(vmsDir), e.Name()))
			}
		}
	}
	return strays
}
