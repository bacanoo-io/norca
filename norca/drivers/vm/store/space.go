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

// view is what the store knows of the pools at one moment.
type view struct {
	s     *Store
	files map[*pool]*poolFiles // of the pools that could be read
	gone  map[*pool]error      // why nobody knows the others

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

	foreign bool // see pool.takeImages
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

// view needs s.mu, also as long as somebody uses it.
func (s *Store) view() *view {
	v := &view{s: s, files: map[*pool]*poolFiles{}, gone: map[*pool]error{}}
	for _, p := range s.pools {
		if err := s.away(p); err != nil {
			v.gone[p], v.blind = err, err
			continue
		}
		v.files[p] = p.files
		if p.files.blind != nil {
			v.blind = p.files.blind
		}
	}
	return v
}

// read looks at all files of a pool, in its turn.
func (s *Store) read(p *pool) (*poolFiles, error) {
	f := &poolFiles{written: map[*booking]int64{}}
	var writing []*booking
	s.mu.Lock()
	for b := range s.bookings {
		if b.pool == p {
			writing = append(writing, b)
		}
	}
	s.mu.Unlock()
	for _, b := range writing {
		// The free space, which comes later, knows about this part already.
		if bytes, err := diskusage.Path(b.path); err == nil {
			f.written[b] = bytes
		}
	}
	var err error
	if f.space, err = p.sys.space(p.current().path); err != nil {
		return nil, fmt.Errorf("the space of the pool %q: %w", p.name, err)
	}

	entries, err := os.ReadDir(p.dir(imagesDir))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		p.alive()
		digest, found := strings.CutSuffix(e.Name(), "."+s.format.Name())
		if !found || !validSum.MatchString(digest) || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		f.images = append(f.images, image{
			pool: p, path: filepath.Join(p.dir(imagesDir), e.Name()), digest: digest, size: info.Size(), used: info.ModTime(),
			foreign: p.current().foreign[digest],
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
		if d.counts {
			take(d.pool, owner, d.size)
		}
	}
	for r := range v.s.removals {
		if r.isMoved && v.sameSpace(r.pool, p) {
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
	free := space.free
	for at, f := range v.files {
		if v.sameSpace(at, p) {
			free = min(free, f.space.free) // what was written there since then
		}
	}
	left := free - p.reserved.of(space.total)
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

	// take is called if there is enough, before anybody else gets the same space. It
	// has s.mu.
	take func(v *view, left int64)

	isLast bool // see isBlind
}

// isBlind says if an image would have to go, and none can because a pool is away. That
// pool can be there again, so it is worth one look.
func (q *question) isBlind(v *view, left int64) bool {
	return !q.isLast && left < q.enough && len(v.gone) > 0
}

// makeRoom returns how much space there is, and what it saw. If only the conversion
// that runs is in the way, the error is that conversion.
func (s *Store) makeRoom(ctx context.Context, q *question) (int64, *view, error) {
	for {
		if err := s.refresh(ctx, q.pool); err != nil {
			return 0, nil, err
		}
		for _, p := range s.sharesSpace(q.pool) {
			_ = s.refresh(ctx, p) // then the view says that it is away
			if ctx.Err() != nil {
				return 0, nil, context.Cause(ctx)
			}
		}
		left, v, oldest, err := s.answer(q)
		switch {
		case err != nil:
			return 0, nil, err
		case oldest != nil:
			if err := s.evict(ctx, oldest); err != nil {
				return 0, nil, err
			}
		case q.isBlind(v, left):
			q.isLast = true
			for p := range v.gone {
				_ = s.refresh(ctx, p)
				if ctx.Err() != nil {
					return 0, nil, context.Cause(ctx)
				}
			}
		default:
			return left, v, nil
		}
	}
}

// sharesSpace returns the other pools on the file system of this one.
func (s *Store) sharesSpace(p *pool) []*pool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.view()
	var others []*pool
	for _, other := range p.others {
		if v.sameSpace(p, other) {
			others = append(others, other)
		}
	}
	return others
}

// answer returns how much space there is, or the image that has to go before.
func (s *Store) answer(q *question) (left int64, v *view, oldest *image, _ error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, nil, nil, errClosed
	}
	v = s.view()
	if err := v.gone[q.pool]; err != nil {
		return 0, nil, nil, err
	}
	v.owner, v.file = q.owner, q.file
	left = q.room(v)
	if q.isBlind(v, left) {
		return left, v, nil, nil
	}
	if left < q.enough {
		unused := v.unused(q.pool)
		var more int64
		for _, i := range unused {
			more += i.size
		}
		if left+more < q.least {
			if c := s.conversion; c != nil && c.file != q.file {
				v.ends = c.file
				enough := q.room(v)+more >= q.least
				v.ends = nil
				if enough {
					return 0, nil, nil, c
				}
			}
			return left, v, nil, nil
		}
		if len(unused) > 0 {
			s.letGo(unused[0].path)
			return left, v, &unused[0], nil
		}
	}
	if q.take != nil {
		q.take(v, left)
	}
	return left, v, nil, nil
}

// letGo says that an image has to go. Nobody begins to use it any more. It needs s.mu.
func (s *Store) letGo(path string) {
	if _, isLeaving := s.leaving[path]; !isLeaving {
		s.leaving[path] = false
	}
}

// evict removes an image after letGo. If it cannot begin, the image stays.
func (s *Store) evict(ctx context.Context, i *image) error {
	err := s.turn(ctx, i.pool, func() error {
		s.mu.Lock()
		_, isLeaving := s.leaving[i.path]
		if isLeaving {
			s.leaving[i.path] = true
		}
		s.mu.Unlock()
		if !isLeaving {
			return nil // another call removed it, or a new one is in its place
		}
		err := os.Remove(i.path)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err == nil {
			err = i.pool.trust(i.digest)
		}
		if err != nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.leaving, i.path)
			return fmt.Errorf("removing an image that nobody uses: %w", err)
		}
		s.log.Info("an image left the cache", "digest", digestPrefix+i.digest, "pool", i.pool.name)
		return nil
	}, func() { delete(s.leaving, i.path) })
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil && !s.leaving[i.path] {
		delete(s.leaving, i.path)
	}
	return err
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

// whenSpace runs try, which asks for space. If a conversion has the space,
// it tells so and tries again after its end.
func (s *Store) whenSpace(ctx context.Context, tell func(reason string), try func() error) error {
	for {
		err := try()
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
			err = try()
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

// admitDisk says if a disk of this size can come into the pool, and then take makes it
// count. What the owner has there already does not count, because the new disk comes in
// its place.
func (s *Store) admitDisk(ctx context.Context, p *pool, owner string, bytes int64, take func()) error {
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
		room: func(v *view) int64 { return v.unpromised(p) },
		take: func(*view, int64) { take() }})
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
	take := func(v *view, left int64) {
		b.bytes, b.short = min(left, wanted), nil
		if left < wanted {
			b.short = v.noSpace(fmt.Sprintf("the pool %q can spare %s", b.pool.name, human(left)))
		}
		s.bookings[b] = struct{}{}
	}
	left, v, err := s.makeRoom(ctx, &question{pool: b.pool, file: b, least: least, enough: enough, room: room, take: take})
	if err != nil {
		return err
	}
	if left < least {
		if b.isImage && left == v.uncached() {
			return v.noSpace(fmt.Sprintf("the image cache has no space for an image: max_size is %s, and images that are in use take %s",
				human(s.maxCache), human(s.maxCache-left)))
		}
		return v.noSpace(fmt.Sprintf("the pool %q has no space for an image: it needs %s, and %s are left",
			b.pool.name, human(least), human(left)))
	}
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
	for _, p := range s.pools {
		if err := s.refresh(s.ctx, p); err != nil && !errors.Is(err, ErrPoolAway) {
			return fmt.Errorf("reading the pool %q: %w", p.name, err)
		}
	}
	for _, p := range s.pools {
		var useless []image
		s.mu.Lock()
		if s.away(p) == nil {
			for _, i := range s.view().unused(p) {
				if i.pool == p && (p != s.cache || i.foreign) {
					s.letGo(i.path)
					useless = append(useless, i)
				}
			}
		}
		s.mu.Unlock()
		for _, i := range useless {
			if err := s.evict(s.ctx, &i); err != nil && !errors.Is(err, ErrPoolAway) {
				return err
			}
		}
	}
	return nil
}
