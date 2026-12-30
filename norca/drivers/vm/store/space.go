// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/diskusage"
)

// view is what is in the pools at one moment.
type view struct {
	s      *Store
	space  map[*pool]fileSystem // the pools that could be read
	gone   map[*pool]error      // the others
	disks  []disk
	images []image

	// blind says why nobody knows all images that are in use. None is deleted then.
	blind error
}

type disk struct {
	pool   *pool
	owner  string
	size   int64  // that the guest sees
	digest string // of its image, empty if nobody knows it
}

type image struct {
	pool   *pool
	path   string
	digest string
	size   int64
	used   time.Time // the last time
}

// promise is the space for the disk of a VM that waits for its image.
type promise struct {
	pool  *pool
	owner string
	size  int64
}

// booking is the space for a file that is being written.
type booking struct {
	pool    *pool
	path    string
	bytes   int64 // how large it can become
	isImage bool  // counts for the size of the cache

	// short says why the file got less than it wanted, or is nil.
	short error
}

// written is how much of the file is on the disk already. The free space of the
// file system knows about it.
func (b *booking) written() int64 {
	bytes, err := diskusage.Path(b.path)
	if err != nil {
		return 0
	}
	return bytes
}

// look reads the pools. It needs s.mu.
func (s *Store) look() *view {
	v := &view{s: s, space: map[*pool]fileSystem{}, gone: map[*pool]error{}}
	for _, p := range s.pools {
		space, err := s.spaceOf(p)
		if err == nil {
			err = v.readImages(p)
		}
		if err == nil {
			err = v.readDisks(p)
		}
		if err != nil {
			v.gone[p] = err
			v.blind = err
			continue
		}
		v.space[p] = space
	}
	return v
}

func (v *view) readImages(p *pool) error {
	entries, err := os.ReadDir(p.dir(imagesDir))
	if err != nil {
		return err
	}
	for _, e := range entries {
		digest, found := strings.CutSuffix(e.Name(), "."+v.s.format.Name())
		if !found || !validSum.MatchString(digest) || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		v.images = append(v.images, image{
			pool: p, path: filepath.Join(p.dir(imagesDir), e.Name()), digest: digest, size: info.Size(), used: info.ModTime(),
		})
	}
	return nil
}

func (v *view) readDisks(p *pool) error {
	entries, err := os.ReadDir(p.dir(vmsDir))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(p.dir(vmsDir), e.Name())
		d := disk{pool: p, owner: e.Name()}
		record, err := readRecord(dir)
		if err == nil {
			d.size, d.digest = record.Size, record.sum
		} else {
			v.blind = fmt.Errorf("nobody can say which image the disk in %s needs: %w", dir, err)
			if d.size, err = diskusage.Path(dir); err != nil {
				return err
			}
		}
		v.disks = append(v.disks, d)
	}
	return nil
}

func (v *view) sameSpace(a, b *pool) bool {
	x, okX := v.space[a]
	y, okY := v.space[b]
	return okX && okY && x.id == y.id
}

// unused returns the images that nobody needs, on the file system of p, and the
// one first that was not used for the longest time.
func (v *view) unused(p *pool) []image {
	if v.blind != nil {
		return nil
	}
	needed := map[string]bool{}
	for _, d := range v.disks {
		needed[d.digest] = true
	}
	for _, digest := range v.s.holds {
		needed[digest] = true
	}
	for _, d := range v.s.making {
		needed[d.digest] = true
	}
	var free []image
	for _, i := range v.images {
		if !needed[i.digest] && v.sameSpace(i.pool, p) {
			free = append(free, i)
		}
	}
	slices.SortFunc(free, func(a, b image) int { return cmp.Or(a.used.Compare(b.used), cmp.Compare(a.path, b.path)) })
	return free
}

// usable is how much of the pool can be promised.
func (v *view) usable(p *pool) int64 {
	total := v.space[p].total
	// A limit far above every disk, so that no sum gets too large for its type.
	return int64(min(float64(total-p.reserved.of(total))*p.overcommit, math.MaxInt64/4))
}

// unpromised is how much of the pool is left for new disks and images: disks count
// with the size that they can get, and images with the size of their file.
func (v *view) unpromised(p *pool) int64 {
	left := v.usable(p)
	owned := map[string]int64{}
	take := func(at *pool, owner string, bytes int64) {
		if v.sameSpace(at, p) {
			left -= bytes
			owned[owner] += bytes
		}
	}
	for _, d := range v.disks {
		take(d.pool, d.owner, d.size)
	}
	for owner, d := range v.s.making {
		take(d.pool, owner, d.size)
	}
	for _, i := range v.images {
		if v.sameSpace(i.pool, p) {
			left -= i.size
		}
	}
	for b := range v.s.bookings {
		if v.sameSpace(b.pool, p) {
			left -= b.bytes
		}
	}
	// The disk that a VM waits for comes in place of the one that it has.
	for w := range v.s.promises {
		if v.sameSpace(w.pool, p) {
			left -= max(0, w.size-owned[w.owner])
		}
	}
	return left
}

// unreserved is the free space that nothing needs yet: not the reserve, and not
// the files that are being written.
func (v *view) unreserved(p *pool) int64 {
	space := v.space[p]
	left := space.free - p.reserved.of(space.total)
	for b := range v.s.bookings {
		if v.sameSpace(b.pool, p) {
			left -= max(0, b.bytes-b.written())
		}
	}
	return left
}

// uncached is how much the cache can still grow.
func (v *view) uncached() int64 {
	left := v.s.maxCache
	for _, i := range v.images {
		if i.pool == v.s.cache {
			left -= i.size
		}
	}
	for b := range v.s.bookings {
		if b.isImage {
			left -= b.bytes
		}
	}
	return left
}

// makeRoom deletes unused images until room returns enough, and returns the last
// answer. If even without all of them it would be less than least, all stay. It
// needs s.mu.
func (s *Store) makeRoom(p *pool, least, enough int64, room func(*view) int64) (int64, *view, error) {
	for {
		v := s.look()
		if err := v.gone[p]; err != nil {
			return 0, v, err
		}
		left := room(v)
		if left >= enough {
			return left, v, nil
		}
		unused := v.unused(p)
		most := left
		for _, i := range unused {
			most += i.size
		}
		if len(unused) == 0 || most < least {
			return left, v, nil
		}
		oldest := unused[0]
		if err := os.Remove(oldest.path); err != nil {
			return left, v, fmt.Errorf("removing an image that nobody uses: %w", err)
		}
		s.log.Info("an image left the cache", "digest", digestPrefix+oldest.digest, "pool", oldest.pool.name)
	}
}

// admitDisk says if a disk of this size can come into the pool. It needs s.mu.
func (s *Store) admitDisk(p *pool, owner string, bytes int64) error {
	// How full the disks are now, whatever was promised.
	left, v, err := s.makeRoom(p, 0, 0, func(v *view) int64 {
		return v.space[p].free - p.reserved.of(v.space[p].total)
	})
	if err != nil {
		return err
	}
	if left < 0 {
		space := v.space[p]
		return v.noSpace(fmt.Sprintf("the pool %q has %s free, and %s are reserved",
			p.name, human(space.free), human(p.reserved.of(space.total))))
	}

	left, v, err = s.makeRoom(p, bytes, bytes, func(v *view) int64 {
		left := v.unpromised(p)
		for _, d := range v.disks {
			if d.owner == owner && v.sameSpace(d.pool, p) {
				left += d.size
			}
		}
		return left
	})
	if err != nil {
		return err
	}
	if left < bytes {
		return v.noSpace(fmt.Sprintf("the pool %q has no space for a disk of %s: %s of %s are left",
			p.name, human(bytes), human(left), human(v.usable(p))))
	}
	return nil
}

// book gives a file the space for as many bytes as it wants, or for less, but not
// for less than least. The space is taken until unbook. A file that is booked
// already can get more.
func (s *Store) book(b *booking, least, wanted int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.bookings, b)
	left, v, err := s.makeRoom(b.pool, least, wanted, func(v *view) int64 {
		// What the file has already is not free any more, and belongs to it.
		left := min(v.unreserved(b.pool)+b.written(), v.unpromised(b.pool))
		if b.isImage {
			left = min(left, v.uncached())
		}
		return left
	})
	if err == nil && left < least {
		text := fmt.Sprintf("the pool %q has no space for an image: it needs %s, and %s are left",
			b.pool.name, human(least), human(left))
		if b.isImage && left == v.uncached() {
			text = fmt.Sprintf("the image cache has no space for an image: max_size is %s, and the images that are in use take the most of it",
				human(s.maxCache))
		}
		err = v.noSpace(text)
	}
	if err != nil {
		return err
	}
	b.bytes, b.short = min(left, wanted), nil
	if left < wanted {
		b.short = v.noSpace(fmt.Sprintf("the pool %q can spare %s", b.pool.name, human(left)))
	}
	s.bookings[b] = struct{}{}
	return nil
}

func (s *Store) unbook(b *booking) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.bookings, b)
}

func (v *view) noSpace(text string) error {
	if v.blind != nil {
		return &spaceError{fmt.Sprintf("%s. No image can leave the cache: %v", text, v.blind), v.blind}
	}
	return &spaceError{text: text}
}

// tidyImages gives the images of the cache their rights, because the group can
// be another one since the last start. An image in another pool is from a time when
// the cache was there. It goes as soon as no disk needs it.
func (s *Store) tidyImages() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.look()
	for p, err := range v.gone {
		return fmt.Errorf("reading the pool %q: %w", p.name, err)
	}
	for _, i := range v.images {
		if i.pool == s.cache {
			if err := s.giveToGroup(i.path); err != nil {
				return err
			}
		}
	}
	for _, p := range s.pools {
		for _, i := range v.unused(p) {
			if i.pool != p || p == s.cache {
				continue
			}
			if err := os.Remove(i.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("removing an image that nobody uses: %w", err)
			}
		}
	}
	return nil
}
