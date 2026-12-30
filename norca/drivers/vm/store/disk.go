// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/bacanoo-io/norca/norca/lib/file"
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

// newDisk is a disk that is not complete yet.
type newDisk struct {
	pool   *pool
	digest string
	size   int64
}

// NewRootDisk makes the root disk of a VM from an image that is in the cache, and
// returns its path. Without a name the pool is that of the cache. A VM has one root
// disk, and an old one has to be removed before.
//
// The file belongs to the agent, and only the agent can read it.
func (s *Store) NewRootDisk(ctx context.Context, owner, digest, pool string, size int64) (string, error) {
	if err := checkOwner(owner); err != nil {
		return "", err
	}
	sum, err := parseDigest(digest)
	if err != nil {
		return "", err
	}
	p, err := s.poolNamed(pool)
	if err != nil {
		return "", err
	}
	if size <= 0 {
		return "", errors.New("root_size has to be above 0")
	}

	image, err := s.beginDisk(owner, &newDisk{pool: p, digest: sum, size: size})
	if err != nil {
		return "", fmt.Errorf("the root disk of %s: %w", owner, err)
	}
	defer s.work.Done()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer context.AfterFunc(s.ctx, func() { cancel(errClosed) })()

	path, err := s.makeDisk(ctx, p, owner, image, &diskRecord{VM: owner, Digest: digestPrefix + sum, Size: size})
	s.mu.Lock()
	delete(s.making, owner)
	s.mu.Unlock()
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return "", fmt.Errorf("the root disk of %s: %w", owner, p.ifFull(err))
	}
	return path, nil
}

// beginDisk takes the space for a disk and holds its image, until the disk leaves
// s.making. It returns the path of the image.
func (s *Store) beginDisk(owner string, d *newDisk) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", errClosed
	}
	if s.making[owner] != nil {
		return "", errors.New("it is being made already")
	}
	// A pool that cannot be read is an error below, if it is the one for this disk.
	if at, _ := s.findDisk(owner); at != nil {
		return "", fmt.Errorf("the VM has a disk already, in the pool %q", at.name)
	}
	image, found, err := s.cached(d.digest)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("the image %s%s is not in the image cache", digestPrefix, d.digest)
	}

	// Its image must not go to make room for it.
	size := d.size
	d.size = 0
	s.making[owner] = d
	if err := s.admitDisk(d.pool, owner, size); err != nil {
		delete(s.making, owner)
		return "", err
	}
	d.size = size
	s.work.Add(1)
	return image, nil
}

// makeDisk makes a directory with the disk and its record in tmp/, and moves it to
// its place as a whole.
func (s *Store) makeDisk(ctx context.Context, p *pool, owner, image string, r *diskRecord) (_ string, err error) {
	dir, err := os.MkdirTemp(p.dir(tmpDir), "disk-")
	if err != nil {
		return "", err
	}
	defer s.removeTmp(dir)
	if err := s.sys.step("disk-made"); err != nil {
		return "", err
	}

	name := rootName + "." + s.format.Name()
	if r.Shared, err = s.format.Clone(ctx, image, filepath.Join(dir, name), r.Size); err != nil {
		return "", err
	}
	if err := s.sys.step("disk-cloned"); err != nil {
		return "", err
	}

	if r.Shared {
		r.Base = image
	}
	text, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	if err := writeSynced(filepath.Join(dir, recordName), text); err != nil {
		return "", err
	}
	if err := errors.Join(os.Chmod(dir, passMode), file.SyncDir(dir)); err != nil {
		return "", err
	}
	if err := s.sys.step("disk-recorded"); err != nil {
		return "", err
	}

	place := filepath.Join(p.dir(vmsDir), owner)
	if err := s.nameDisk(ctx, p, owner, dir, place); err != nil {
		return "", err
	}
	err = file.SyncDir(p.dir(vmsDir))
	if err == nil {
		err = s.sys.step("disk-named")
	}
	if err != nil {
		// The caller learns no path, so nobody would remove the disk.
		return "", errors.Join(err, os.RemoveAll(place))
	}
	return filepath.Join(place, name), nil
}

// nameDisk gives a complete disk its place. From this moment on it counts as a
// disk, and no more as one that is being made.
func (s *Store) nameDisk(ctx context.Context, p *pool, owner, dir, place string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.check(); err != nil {
		return err
	}
	if err := os.Rename(dir, place); err != nil {
		return err
	}
	delete(s.making, owner)
	return nil
}

// findDisk returns the pool that has a disk of this owner. If there is none, but a
// pool cannot be read, the error says so. It needs s.mu.
func (s *Store) findDisk(owner string) (*pool, error) {
	var errs []error
	for _, p := range s.pools {
		if err := p.check(); err != nil {
			errs = append(errs, err)
			continue
		}
		_, err := os.Lstat(filepath.Join(p.dir(vmsDir), owner))
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return nil, errors.Join(errs...)
}

// RemoveRootDisk deletes the root disk of a VM. It is no error if there is none.
// The VM must not run any more. The image stays in the cache.
func (s *Store) RemoveRootDisk(owner string) error {
	if err := checkOwner(owner); err != nil {
		return err
	}
	p, gone, err := s.takeDiskAway(owner)
	if err == nil && p != nil {
		// Without the lock: a large file takes its time.
		defer s.work.Done()
		err = p.ifFull(errors.Join(s.sys.step("disk-gone"), os.RemoveAll(gone)))
	}
	if err != nil {
		return fmt.Errorf("removing the root disk of %s: %w", owner, err)
	}
	return nil
}

// takeDiskAway moves the disk of a VM to tmp/, and returns where it is. So a disk
// loses its place as a whole, and one that is half deleted is never taken for a
// disk, also if the agent ends then. The pool is nil if there is no disk.
func (s *Store) takeDiskAway(owner string) (_ *pool, gone string, _ error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return nil, "", errClosed
	case s.making[owner] != nil:
		return nil, "", errors.New("it is being made")
	}
	p, err := s.findDisk(owner)
	if p == nil {
		return nil, "", err
	}
	// It makes no directory for it: that can fail in a full pool, and then nobody
	// could make space.
	s.removed++
	gone = filepath.Join(p.dir(tmpDir), fmt.Sprintf("gone-%d", s.removed))
	if err := os.Rename(filepath.Join(p.dir(vmsDir), owner), gone); err != nil {
		return nil, "", p.ifFull(err)
	}
	s.work.Add(1)
	return p, gone, nil
}

// Strays returns the paths of all in the places of disks whose owner is not known.
// It deletes nothing: only an operator can say if it is needed. A pool that cannot
// be read is left out, see Space.
func (s *Store) Strays(known func(owner string) bool) []string {
	var strays []string
	for _, p := range s.pools {
		s.mu.Lock()
		err := p.check()
		var entries []os.DirEntry
		if err == nil {
			entries, err = os.ReadDir(p.dir(vmsDir))
		}
		s.mu.Unlock()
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
