// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/diskusage"
)

// view is what is in the pools at one moment.
type view struct {
	s     *Store
	files map[*pool]*poolFiles // of the pools that could be read
	gone  map[*pool]error      // the others

	// blind says why nobody knows all images that are in use. None is deleted then.
	blind error

	// What does not count in a question for space: the file and the disk that ask, and
	// the conversion that ends soon.
	file, ends *booking
	owner      string
}

// poolFiles is what one pool has.
type poolFiles struct {
	space   fileSystem
	disks   []disk
	images  []image
	written map[*booking]int64
	blind   error // see view
}

type disk struct {
	pool   *pool
	owner  string
	size   int64  // that the guest sees
	digest string // of its image

	unknown error // there is no record that says the digest
}

type image struct {
	pool   *pool
	path   string
	digest string
	size   int64
	used   time.Time // the last time
}

// promise is the space for the disk of a VM whose image is loaded. It is kept until
// the disk is made.
type promise struct {
	pool *pool
	size int64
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

// look reads the pools, in decide.
func (s *Store) look(ctx context.Context) (*view, error) {
	v := &view{s: s, files: map[*pool]*poolFiles{}, gone: map[*pool]error{}}
	for _, p := range s.pools {
		var writing []*booking
		s.mu.Lock()
		for b := range s.bookings {
			if b.pool == p {
				writing = append(writing, b)
			}
		}
		s.mu.Unlock()
		files, err := ask(ctx, p, func() (*poolFiles, error) { return p.read(s.format.Name(), writing) })
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		if err != nil {
			v.gone[p], v.blind = err, err
			continue
		}
		v.files[p] = files
		if files.blind != nil {
			v.blind = files.blind
		}
	}
	return v, nil
}

// read looks at all files of a pool.
func (p *pool) read(format string, writing []*booking) (*poolFiles, error) {
	space, err := p.space()
	if err != nil {
		return nil, err
	}
	f := &poolFiles{space: space, written: map[*booking]int64{}}
	for _, b := range writing {
		// The free space knows about this part already.
		if bytes, err := diskusage.Path(b.path); err == nil {
			f.written[b] = bytes
		}
	}

	entries, err := os.ReadDir(p.dir(imagesDir))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		p.alive()
		digest, found := strings.CutSuffix(e.Name(), "."+format)
		if !found || !validSum.MatchString(digest) || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		f.images = append(f.images, image{
			pool: p, path: filepath.Join(p.dir(imagesDir), e.Name()), digest: digest, size: info.Size(), used: info.ModTime(),
		})
	}

	if entries, err = os.ReadDir(p.dir(vmsDir)); err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p.alive()
		d, err := p.readDisk(e.Name())
		if err != nil {
			return nil, err
		}
		if d.unknown != nil {
			f.blind = fmt.Errorf("nobody can say which image the disk in %s needs: %w", filepath.Join(p.dir(vmsDir), d.owner), d.unknown)
		}
		f.disks = append(f.disks, *d)
	}
	return f, nil
}

// readDisk describes a disk by its record.
func (p *pool) readDisk(owner string) (*disk, error) {
	dir := filepath.Join(p.dir(vmsDir), owner)
	d := &disk{pool: p, owner: owner}
	record, err := readRecord(dir)
	if err != nil {
		d.unknown = err
		d.size, err = diskusage.Path(dir)
		return d, err
	}
	d.size, d.digest = record.Size, record.sum
	return d, nil
}

func (v *view) sameSpace(a, b *pool) bool {
	x, y := v.files[a], v.files[b]
	return x != nil && y != nil && x.space.id == y.space.id
}

// counts says if the space of a file that is written is missing for the others.
func (v *view) counts(b *booking) bool { return b != v.file && b != v.ends }

// unused returns the images that nobody needs, on the file system of p, and the
// one first that was not used for the longest time. It needs s.mu.
func (v *view) unused(p *pool) []image {
	if v.blind != nil {
		return nil
	}
	needed := map[string]bool{}
	for _, f := range v.files {
		for _, d := range f.disks {
			needed[d.digest] = true
		}
	}
	for _, digest := range v.s.holds {
		needed[digest] = true
	}
	for _, d := range v.s.making {
		needed[d.digest] = true
	}
	var free []image
	for at, f := range v.files {
		for _, i := range f.images {
			if !needed[i.digest] && v.sameSpace(at, p) {
				free = append(free, i)
			}
		}
	}
	slices.SortFunc(free, func(a, b image) int { return cmp.Or(a.used.Compare(b.used), cmp.Compare(a.path, b.path)) })
	return free
}

// usable is how much of the pool can be promised.
func (v *view) usable(p *pool) int64 {
	total := v.files[p].space.total
	// A limit far above every disk, so that no sum gets too large for its type.
	return int64(min(float64(total-p.reserved.of(total))*p.overcommit, math.MaxInt64/4))
}

// unpromised is how much of the pool is left for new disks and images: disks count
// with the size that they can get, and images with the size of their file. A disk
// that is removed counts until all of it is gone. It needs s.mu.
func (v *view) unpromised(p *pool) int64 {
	left := v.usable(p)
	owned := map[string]int64{}
	take := func(at *pool, owner string, bytes int64) {
		if owner != v.owner && v.sameSpace(at, p) {
			left -= bytes
			owned[owner] += bytes
		}
	}
	for at, f := range v.files {
		for _, d := range f.disks {
			take(at, d.owner, d.size)
		}
		for _, i := range f.images {
			if v.sameSpace(at, p) {
				left -= i.size
			}
		}
	}
	for owner, d := range v.s.making {
		if !d.placed {
			take(d.pool, owner, d.size)
		}
	}
	for r := range v.s.removals {
		if v.sameSpace(r.pool, p) {
			left -= r.size
		}
	}
	for b := range v.s.bookings {
		if v.counts(b) && v.sameSpace(b.pool, p) {
			left -= b.bytes
		}
	}
	// The disk that a VM waits for comes in place of the one that it has.
	for owner, w := range v.s.promises {
		if owner != v.owner && v.sameSpace(w.pool, p) {
			left -= max(0, w.size-owned[owner])
		}
	}
	return left
}

// unreserved is the free space that nothing needs yet: not the reserve, and not
// the files that are being written. It needs s.mu.
func (v *view) unreserved(p *pool) int64 {
	space := v.files[p].space
	left := space.free - p.reserved.of(space.total)
	for b := range v.s.bookings {
		if v.counts(b) && v.sameSpace(b.pool, p) {
			left -= max(0, b.bytes-v.files[b.pool].written[b])
		}
	}
	return left
}

// uncached is how much the cache can still grow, for the conversion that asks. There
// is no other one.
func (v *view) uncached() int64 {
	left := v.s.maxCache
	for _, i := range v.files[v.s.cache].images {
		left -= i.size
	}
	return left
}

// question asks for space in a pool.
type question struct {
	pool  *pool
	owner string   // of the disk that needs it
	file  *booking // that needs it

	// At least this much is needed, and images that nobody uses go until there is
	// enough. If even without all of them it would be less than least, all stay.
	least, enough int64

	room func(*view) int64 // what there is. It has s.mu
}

// makeRoom returns how much space there is, and what it saw. If only the conversion
// that runs is in the way, the error is that conversion.
func (s *Store) makeRoom(ctx context.Context, q *question) (int64, *view, error) {
	for {
		v, err := s.look(ctx)
		if err != nil {
			return 0, nil, err
		}
		if err := v.gone[q.pool]; err != nil {
			return 0, nil, err
		}
		v.owner, v.file = q.owner, q.file
		left, oldest, err := v.answer(q)
		if oldest == nil {
			return left, v, err
		}
		_, err = ask(ctx, oldest.pool, func() (struct{}, error) { return struct{}{}, oldest.pool.removeImage(oldest) })
		if err != nil {
			return 0, nil, err
		}
		s.log.Info("an image left the cache", "digest", digestPrefix+oldest.digest, "pool", oldest.pool.name)
	}
}

// answer returns how much space there is, or the image that has to go before.
func (v *view) answer(q *question) (left int64, oldest *image, _ error) {
	v.s.mu.Lock()
	defer v.s.mu.Unlock()
	left = q.room(v)
	if left >= q.enough {
		return left, nil, nil
	}
	unused := v.unused(q.pool)
	var more int64
	for _, i := range unused {
		more += i.size
	}
	if left+more < q.least {
		if c := v.s.conversion; c != nil && c.file != q.file {
			v.ends = c.file
			enough := q.room(v)+more >= q.least
			v.ends = nil
			if enough {
				return 0, nil, c
			}
		}
		return left, nil, nil
	}
	if len(unused) == 0 {
		return left, nil, nil
	}
	return left, &unused[0], nil
}

func (p *pool) removeImage(i *image) error {
	if err := p.ready(); err != nil {
		return err
	}
	if err := os.Remove(i.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing an image that nobody uses: %w", err)
	}
	return nil
}

// conversion makes the disk of an image. Nobody knows before how large it gets, so it
// takes all the space that it could need, and often that is all there is. So there is
// one at a time, and who would have space without it waits for its end. It is an
// error for these.
type conversion struct {
	image string
	file  *booking
	done  chan struct{}

	// asked are the calls that wait. The next conversion begins when they have what
	// they need, or it would take the space again.
	asked sync.WaitGroup
}

func (c *conversion) Error() string { return "the image " + c.image + " is being converted" }

// beginConversion waits for its turn.
func (s *Store) beginConversion(l *load, file *booking) (*conversion, error) {
	select {
	case s.converting <- struct{}{}:
	default:
		text := "the image " + l.src.Name + " waits for its conversion"
		s.mu.Lock()
		if c := s.conversion; c != nil {
			text = "the image " + l.src.Name + " waits, because " + c.Error()
		}
		s.mu.Unlock()
		s.update(l, func(now *status) { now.text = text })
		select {
		case s.converting <- struct{}{}:
		case <-l.ctx.Done():
			return nil, context.Cause(l.ctx)
		}
	}
	c := &conversion{image: l.src.Name, file: file, done: make(chan struct{})}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conversion = c
	return c, nil
}

// endConversion gives the space free. The file is gone, or it is an image now.
func (s *Store) endConversion(c *conversion) {
	s.mu.Lock()
	delete(s.bookings, c.file)
	s.conversion = nil
	s.mu.Unlock()
	close(c.done)
	s.goOn(func() {
		c.asked.Wait()
		<-s.converting
	}, s.cache)
}

// whenSpace runs try, which asks for space, in decide. If a conversion has the space,
// it tells so and tries again after its end.
func (s *Store) whenSpace(ctx context.Context, tell func(reason string), try func() error) error {
	for {
		err := s.decide(ctx, try)
		c, ok := errors.AsType[*conversion](err)
		if !ok {
			return err
		}
		tell(c.Error())

		s.mu.Lock()
		waits := s.conversion == c
		if waits {
			c.asked.Add(1)
		}
		s.mu.Unlock()
		if !waits {
			continue
		}
		select {
		case <-c.done:
			err = s.decide(ctx, try)
		case <-ctx.Done():
			err = context.Cause(ctx)
		case <-s.ctx.Done():
			err = errClosed
		}
		c.asked.Done()
		if _, again := errors.AsType[*conversion](err); !again {
			return err
		}
	}
}

// admitDisk says if a disk of this size can come into the pool, in decide. What the
// owner has there already does not count, because the new disk comes in its place.
func (s *Store) admitDisk(ctx context.Context, p *pool, owner string, bytes int64) error {
	// How full the disks are now, whatever was promised.
	left, v, err := s.makeRoom(ctx, &question{pool: p, owner: owner, room: func(v *view) int64 {
		space := v.files[p].space
		return space.free - p.reserved.of(space.total)
	}})
	if err != nil {
		return err
	}
	if left < 0 {
		space := v.files[p].space
		return v.noSpace(fmt.Sprintf("the pool %q has %s free, and %s are reserved",
			p.name, human(space.free), human(p.reserved.of(space.total))))
	}

	left, v, err = s.makeRoom(ctx, &question{pool: p, owner: owner, least: bytes, enough: bytes,
		room: func(v *view) int64 { return v.unpromised(p) }})
	if err != nil {
		return err
	}
	if left < bytes {
		return v.noSpace(fmt.Sprintf("the pool %q has no space for a disk of %s: %s of %s are left",
			p.name, human(bytes), human(left), human(v.usable(p))))
	}
	return nil
}

// book gives a file of a load the space for as many bytes as it wants, or for less,
// but not for less than least. Images that nobody uses go until it has enough. The
// space is taken until unbook. A file that is booked already can get more.
func (s *Store) book(ctx context.Context, b *booking, least, enough, wanted int64) error {
	// What the file has already is not free any more, and belongs to it.
	room := func(v *view) int64 {
		left := min(v.unreserved(b.pool)+v.files[b.pool].written[b], v.unpromised(b.pool))
		if b.isImage {
			left = min(left, v.uncached())
		}
		return left
	}
	left, v, err := s.makeRoom(ctx, &question{pool: b.pool, file: b, least: least, enough: enough, room: room})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if left < least {
		if b.isImage && left == v.uncached() {
			return v.noSpace(fmt.Sprintf("the image cache has no space for an image: max_size is %s, and images that are in use take %s",
				human(s.maxCache), human(s.maxCache-left)))
		}
		return v.noSpace(fmt.Sprintf("the pool %q has no space for an image: it needs %s, and %s are left",
			b.pool.name, human(least), human(left)))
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

// tidyImages takes away images that nobody uses and that are of no use: those that
// belonged to another user, and those in another pool, from a time when the cache was
// there. The others go when their space is needed.
func (s *Store) tidyImages() error {
	return s.decide(s.ctx, func() error {
		v, err := s.look(s.ctx)
		if err != nil {
			return err
		}
		for p, err := range v.gone {
			if !isAway(err) {
				return fmt.Errorf("reading the pool %q: %w", p.name, err)
			}
		}
		for p := range v.files {
			s.mu.Lock()
			unused := v.unused(p)
			s.mu.Unlock()
			for _, i := range unused {
				if i.pool != p || p == s.cache && !p.current().foreign[i.digest] {
					continue
				}
				_, err := ask(s.ctx, p, func() (struct{}, error) { return struct{}{}, p.removeImage(&i) })
				if err != nil && !isAway(err) {
					return err
				}
			}
		}
		return nil
	})
}
