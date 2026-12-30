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
	"time"

	"github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/lib/file"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// ImageRequest asks for the image of a VM.
type ImageRequest struct {
	Owner  string // the ID of the VM
	Digest string // "sha256:" and the digest of the file in the source

	// RootSize is the size of the root disk that the image is for, and Pool is where
	// it will be. A disk that does not fit is refused before anything is loaded.
	RootSize int64
	Pool     string

	// Source says where the image is. It is asked only when the image is not in the
	// cache.
	Source func(ctx context.Context) (*structs.VMImageSource, error)

	// Progress gets a text for the user now and then. It can be nil.
	Progress func(text string)
}

// load brings one image into the cache, for all callers that wait for it.
type load struct {
	digest string
	src    structs.VMImageSource
	ctx    context.Context // ends when nobody waits any more
	cancel context.CancelFunc

	// These belong to the work that loads.
	dir        string   // in tmp/
	came, made *booking // the file as it comes, and the disk of the cache
	conversion *conversion
	whole      bool // the server says where the file ends, so a part of it is no whole one

	// These need Store.mu.
	waiters map[*waiter]struct{}
	status  status
	changed chan struct{} // closed with each change of status
}

// waiter is one call of Image that waits for a load.
type waiter struct{ owner string }

type status struct {
	text    string
	virtual int64 // the size that a guest would see, 0 if nobody knows it yet
	done    bool
	err     error
}

// Image makes sure that the image is in the cache, and holds it for the owner until
// Release. It also keeps the space for the root disk, until NewRootDisk or Release.
// After an error the owner has what it had before.
//
// A VM that gets no disk loses all this after some minutes. Its task can end between
// the two calls, and then nobody calls Release.
//
// An error that is the same at the next try is not recoverable, see structs.Recoverable.
//
// VMs that need the same image at the same time share one load. It goes on as long
// as one of them waits. Each caller asks its own source first, so what one of them
// may not have is no error of the others.
//
// An error never has the address of the image in it, because it can have a password.
func (s *Store) Image(ctx context.Context, r *ImageRequest) (err error) {
	digest, p, err := s.checkRequest(r)
	if err != nil {
		return lasting(err)
	}
	defer s.keepHold(r.Owner)(true)
	defer s.asBefore(r.Owner)(&err)

	var found bool
	err = s.decide(ctx, func() (err error) {
		found, err = s.hold(ctx, r.Owner, digest)
		return err
	})
	if err != nil {
		return err
	}
	var src *structs.VMImageSource
	if found {
		err = s.checkCached(ctx, r, digest)
	} else {
		src, err = askSource(ctx, r, digest)
	}
	if err != nil {
		return err
	}
	if err := s.keepSpace(ctx, r, p); err != nil || found {
		return err
	}

	for {
		l, w, err := s.join(ctx, r.Owner, digest, src)
		if err != nil {
			return err
		}
		if l == nil {
			return s.checkCached(ctx, r, digest)
		}
		failed, err := s.wait(ctx, l, w, r)
		// Another source with the same image can work where this one did not. A pool
		// without space is the same for all.
		if failed && l.src != *src && !errors.Is(err, ErrNoSpace) {
			continue
		}
		return err
	}
}

// Release ends the hold of an owner, and gives the space free that was kept for its
// disk. A disk that it has still needs the image, and that alone keeps it in the cache.
func (s *Store) Release(owner string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.holds, owner)
	delete(s.promises, owner)
	s.stopTimer(owner)
}

// keepHold lets an owner keep what it has during a call. The result is for the end of
// the call: what is held then ends some time later if there is no other call. So a
// call that comes late loads the image again, and that is all.
func (s *Store) keepHold(owner string) (end func(isLimited bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopTimer(owner)
	return func(isLimited bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.stopTimer(owner)
		if s.closed || !isLimited || s.holds[owner] == "" && s.promises[owner] == nil {
			return
		}
		var timer *time.Timer
		timer = time.AfterFunc(s.sys.hold, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.timers[owner] != timer {
				return // another call came
			}
			delete(s.holds, owner)
			delete(s.promises, owner)
			delete(s.timers, owner)
			s.log.Info("a VM has its image and did not get a disk, so its image and its space are free again", "owner", owner)
		})
		s.timers[owner] = timer
	}
}

// stopTimer needs s.mu.
func (s *Store) stopTimer(owner string) {
	if timer := s.timers[owner]; timer != nil {
		timer.Stop()
		delete(s.timers, owner)
	}
}

func (s *Store) checkRequest(r *ImageRequest) (digest string, _ *pool, _ error) {
	if err := checkOwner(r.Owner); err != nil {
		return "", nil, err
	}
	digest, err := parseDigest(r.Digest)
	if err != nil {
		return "", nil, err
	}
	if r.RootSize <= 0 {
		return "", nil, errors.New("root_size has to be above 0")
	}
	if r.Source == nil {
		return "", nil, errors.New("the image has no source")
	}
	p, err := s.poolNamed(r.Pool)
	return digest, p, err
}

func askSource(ctx context.Context, r *ImageRequest, digest string) (*structs.VMImageSource, error) {
	answer, err := r.Source(ctx)
	if err != nil {
		return nil, fmt.Errorf("asking for the source of the image: %w", err)
	}
	src := *answer
	if src.Format == "" {
		src.Format = structs.VMImageFormatQCOW2
	}
	switch sum, err := parseDigest(src.Digest); {
	case err != nil:
		return nil, lasting(fmt.Errorf("the image %s: %w", src.Name, err))
	case sum != digest:
		return nil, lasting(fmt.Errorf("the source has another image with the name %s now: %s, and this VM needs %s%s",
			src.Name, src.Digest, digestPrefix, digest))
	case src.Format != structs.VMImageFormatQCOW2 && src.Format != structs.VMImageFormatRaw:
		return nil, lasting(fmt.Errorf("the image %s has the format %q, which is not supported", src.Name, src.Format))
	}
	return &src, nil
}

// asBefore returns a function that gives the owner back what it has now, if there was
// an error.
func (s *Store) asBefore(owner string) func(err *error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	digest, held := s.holds[owner]
	space := s.promises[owner]
	return func(err *error) {
		if *err == nil {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.holds, owner)
		delete(s.promises, owner)
		if held {
			s.holds[owner] = digest
		}
		if space != nil {
			s.promises[owner] = space
		}
	}
}

func (s *Store) imagePath(digest string) string {
	return filepath.Join(s.cache.dir(imagesDir), digest+"."+s.format.Name())
}

// cached returns the path of an image in the cache, in decide.
func (s *Store) cached(ctx context.Context, digest string) (path string, found bool, _ error) {
	return s.cachedAnd(ctx, digest, func(string) {})
}

func (s *Store) cachedAnd(ctx context.Context, digest string, then func(path string)) (path string, found bool, _ error) {
	path, err := ask(ctx, s.cache, func() (string, error) {
		if err := s.cache.ready(); err != nil {
			return "", err
		}
		path := s.imagePath(digest)
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return "", nil
		case err != nil:
			return "", err
		case !info.Mode().IsRegular():
			return "", fmt.Errorf("%s is not a file", path)
		}
		then(path)
		return path, nil
	})
	return path, path != "", err
}

// hold holds an image if it is in the cache, in decide.
func (s *Store) hold(ctx context.Context, owner, digest string) (found bool, _ error) {
	_, found, err := s.cachedAnd(ctx, digest, func(path string) {
		// The time of the file says when it was used for the last time, also to the
		// next agent.
		now := time.Now()
		if err := os.Chtimes(path, now, now); err != nil {
			s.log.Warn("cannot set the time of an image", "path", path, "error", err)
		}
	})
	if err != nil || !found {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, errClosed
	}
	s.holds[owner] = digest
	return true, nil
}

// checkCached compares an image that the owner holds with the size of its disk.
func (s *Store) checkCached(ctx context.Context, r *ImageRequest, digest string) error {
	var virtual int64
	var err error
	done := make(chan struct{})
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errClosed
	}
	s.goOn(func() {
		defer close(done)
		virtual, err = s.format.Inspect(ctx, s.imagePath(digest), s.format.Name())
	}, s.cache)
	s.mu.Unlock()
	if err := s.await(ctx, s.cache, done); err != nil {
		return err
	}
	if err != nil {
		return err
	}
	return checkRootSize(digestPrefix+digest, virtual, r.RootSize)
}

func checkRootSize(name string, virtual, rootSize int64) error {
	if virtual > rootSize {
		return lasting(fmt.Errorf("the image %s needs a disk of at least %s, and root_size is %s", name, human(virtual), human(rootSize)))
	}
	return nil
}

// keepSpace keeps the space for the disk of a VM. So its image and other VMs do not
// take it, and a VM without space learns it before the load.
func (s *Store) keepSpace(ctx context.Context, r *ImageRequest, p *pool) error {
	tell := func(reason string) {
		if r.Progress != nil {
			r.Progress(fmt.Sprintf("waiting for space in the pool %q, because %s", p.name, reason))
		}
	}
	return s.whenSpace(ctx, tell, func() error {
		if err := s.admitDisk(ctx, p, r.Owner, r.RootSize); err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.promises[r.Owner] = &promise{pool: p, size: r.RootSize}
		return nil
	})
}

// join adds a caller to the load of an image, or begins one. The load is nil if the
// image came meanwhile. The owner holds it then.
func (s *Store) join(ctx context.Context, owner, digest string, src *structs.VMImageSource) (l *load, w *waiter, err error) {
	err = s.decide(ctx, func() error {
		if found, err := s.hold(ctx, owner, digest); err != nil || found {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return errClosed
		}
		if l = s.loads[digest]; l == nil {
			ctx, cancel := context.WithCancel(s.ctx)
			l = &load{
				digest: digest, src: *src, ctx: ctx, cancel: cancel,
				waiters: map[*waiter]struct{}{},
				status:  status{text: "loading the image " + src.Name},
				changed: make(chan struct{}),
			}
			s.loads[digest] = l
			s.goOn(func() { s.run(l) }, s.cache)
		}
		w = &waiter{owner: owner}
		l.waiters[w] = struct{}{}
		return nil
	})
	return l, w, err
}

// wait returns when the load ends, or when it has no use for this caller. failed
// says that the error is that of the load.
func (s *Store) wait(ctx context.Context, l *load, w *waiter, r *ImageRequest) (failed bool, _ error) {
	defer s.leave(l, w)
	for shown := ""; ; {
		s.mu.Lock()
		now, changed := l.status, l.changed
		s.mu.Unlock()

		if r.Progress != nil && now.text != shown {
			r.Progress(now.text)
			shown = now.text
		}
		if err := checkRootSize(l.src.Name, now.virtual, r.RootSize); err != nil {
			return false, err
		}
		if now.done {
			return now.err != nil, now.err
		}
		if err := s.await(ctx, s.cache, changed); err != nil {
			return false, err
		}
	}
}

// leave ends the load with its last caller. The next one that needs the image
// begins a new one.
func (s *Store) leave(l *load, w *waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(l.waiters, w)
	if len(l.waiters) > 0 {
		return
	}
	l.cancel()
	if s.loads[l.digest] == l {
		delete(s.loads, l.digest)
	}
}

// update changes the status of a load and tells its callers.
func (s *Store) update(l *load, change func(*status)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&l.status)
	close(l.changed)
	l.changed = make(chan struct{})
}

func (s *Store) run(l *load) {
	defer l.cancel()
	start := time.Now()
	err := s.loadImage(l)
	// If the pool hangs, this waits until it answers. The callers have left then.
	s.removeTmp(s.cache, l.dir) // first the files, then their space
	s.unbook(l.came)
	if l.conversion != nil {
		s.endConversion(l.conversion)
	}
	switch {
	case err == nil:
		metrics.MeasureSince([]string{"client", "vm", "image_load"}, start)
		s.log.Info("an image came into the cache", "image", l.src.Name, "digest", digestPrefix+l.digest,
			"duration", time.Since(start))
	case l.ctx.Err() != nil:
		err = context.Cause(l.ctx)
	default:
		err = fmt.Errorf("loading the image %s: %w", l.src.Name, s.cache.ifFull(err))
	}

	s.mu.Lock()
	if s.loads[l.digest] == l {
		delete(s.loads, l.digest)
	}
	s.mu.Unlock()
	s.update(l, func(now *status) { now.done, now.err = true, err })
}

// loadImage loads the file of an image, checks it, and makes a clean disk from it.
// Nothing reads the file before its digest is right. The caller takes away what stays.
func (s *Store) loadImage(l *load) error {
	l.dir = s.tmpName(s.cache, "load")
	l.came = &booking{pool: s.cache, path: filepath.Join(l.dir, "download")}
	l.made = &booking{pool: s.cache, path: filepath.Join(l.dir, "image"), isImage: true}
	_, err := ask(l.ctx, s.cache, func() (struct{}, error) {
		if err := s.cache.ready(); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, os.Mkdir(l.dir, 0o700)
	})
	if err != nil {
		return err
	}
	if err := s.sys.step("load-made"); err != nil {
		return err
	}

	if err := s.download(l, l.came); err != nil {
		return err
	}
	if err := s.sys.step("loaded"); err != nil {
		return err
	}

	if err := s.convert(l); err != nil {
		return err
	}
	if err := s.sys.step("converted"); err != nil {
		return err
	}
	if err := s.cache.giveToGroup(l.made.path); err != nil {
		return err
	}
	if err := s.sys.step("image-ready"); err != nil {
		return err
	}

	if err := s.nameImage(l); err != nil {
		return err
	}
	return errors.Join(file.SyncDir(s.cache.dir(imagesDir)), s.sys.step("image-named"))
}

// convert makes the disk of the cache. Nothing of the header of a stranger is in it.
func (s *Store) convert(l *load) error {
	from, made := l.came.path, l.made
	virtual, err := s.format.Inspect(l.ctx, from, l.src.Format)
	if errors.Is(err, virt.ErrBadImage) {
		return lasting(err)
	}
	if err != nil {
		return err
	}
	s.update(l, func(now *status) { now.virtual = virtual })
	if l.conversion, err = s.beginConversion(l, made); err != nil {
		return err
	}
	s.update(l, func(now *status) { now.text = "converting the image " + l.src.Name })

	// A small file can become a disk of any size. So it gets the space that a full
	// disk needs, or what the pool can spare if that is less. But most images are mostly
	// empty. So only if a usual size is too little, all images that nobody uses go.
	full := fullDisk(virtual)
	for _, enough := range []int64{min(full, fullDisk(3*l.came.bytes)), full} {
		before := made.bytes
		if bookErr := s.decide(l.ctx, func() error { return s.book(l.ctx, made, 1, enough, full) }); bookErr != nil {
			return errors.Join(err, bookErr)
		}
		if made.bytes <= before {
			break
		}
		err = s.format.Convert(l.ctx, from, l.src.Format, made.path, made.bytes)
		if !errors.Is(err, virt.ErrNeedsMore) {
			return err
		}
	}
	if made.short != nil {
		return &spaceError{fmt.Sprintf("%v (%v)", err, made.short), err}
	}
	return err
}

// fullDisk is more than the file of a full disk of this size ever takes: its
// content and its tables.
func fullDisk(virtual int64) int64 {
	const tables = 1 << 20
	if virtual > 1<<61 {
		return 1 << 62
	}
	return virtual + virtual/1024 + tables
}

// nameImage gives a complete image its name, and all that wait for it hold it.
func (s *Store) nameImage(l *load) error {
	return s.decide(l.ctx, func() error {
		// Not with the context: this is over at once.
		_, err := ask(context.Background(), s.cache, func() (struct{}, error) {
			if err := s.cache.ready(); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, os.Rename(l.made.path, s.imagePath(l.digest))
		})
		if err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for w := range l.waiters {
			s.holds[w.owner] = l.digest
		}
		return nil
	})
}
