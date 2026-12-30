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
// Release. After an error the owner holds what it held before.
//
// VMs that need the same image at the same time share one load. It goes on as long
// as one of them waits. Each caller asks its own source first, so what one of them
// may not have is no error of the others.
//
// An error never has the address of the image in it, because it can have a password.
func (s *Store) Image(ctx context.Context, r *ImageRequest) (err error) {
	digest, p, err := s.checkRequest(r)
	if err != nil {
		return err
	}
	defer s.holdAsBefore(r.Owner)(&err)

	switch found, err := s.holdCached(r.Owner, digest); {
	case err != nil:
		return err
	case found:
		return s.checkCached(ctx, r, digest)
	}
	src, err := askSource(ctx, r, digest)
	if err != nil {
		return err
	}
	done, err := s.promise(r, p)
	if err != nil {
		return err
	}
	defer done()

	for {
		l, w, err := s.join(r.Owner, digest, src)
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

// Release ends the hold of an owner. Its disk still needs the image, and that alone
// keeps it in the cache.
func (s *Store) Release(owner string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.holds, owner)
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
		return nil, fmt.Errorf("the image %s: %w", src.Name, err)
	case sum != digest:
		return nil, fmt.Errorf("the source has another image with the name %s now: %s, and this VM needs %s%s",
			src.Name, src.Digest, digestPrefix, digest)
	case src.Format != structs.VMImageFormatQCOW2 && src.Format != structs.VMImageFormatRaw:
		return nil, fmt.Errorf("the image %s has the format %q, which is not supported", src.Name, src.Format)
	}
	return &src, nil
}

// holdAsBefore returns a function that gives the owner back what it holds now, if
// there was an error.
func (s *Store) holdAsBefore(owner string) func(err *error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before, held := s.holds[owner]
	return func(err *error) {
		if *err == nil {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if held {
			s.holds[owner] = before
		} else {
			delete(s.holds, owner)
		}
	}
}

func (s *Store) imagePath(digest string) string {
	return filepath.Join(s.cache.dir(imagesDir), digest+"."+s.format.Name())
}

// cached returns the path of an image in the cache. It needs s.mu.
func (s *Store) cached(digest string) (path string, found bool, _ error) {
	if err := s.cache.check(); err != nil {
		return "", false, err
	}
	path = s.imagePath(digest)
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", false, nil
	case err != nil:
		return "", false, err
	case !info.Mode().IsRegular():
		return "", false, fmt.Errorf("%s is not a file", path)
	}
	return path, true, nil
}

// holdCached holds an image if it is in the cache.
func (s *Store) holdCached(owner, digest string) (found bool, _ error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, errClosed
	}
	return s.hold(owner, digest)
}

func (s *Store) hold(owner, digest string) (found bool, _ error) {
	path, found, err := s.cached(digest)
	if err != nil || !found {
		return false, err
	}
	s.holds[owner] = digest
	// The time of the file says when it was used for the last time, also to the next
	// agent.
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		s.log.Warn("cannot set the time of an image", "path", path, "error", err)
	}
	return true, nil
}

// checkCached compares an image that the owner holds with the size of its disk.
func (s *Store) checkCached(ctx context.Context, r *ImageRequest, digest string) error {
	virtual, err := s.format.Inspect(ctx, s.imagePath(digest), s.format.Name())
	if err != nil {
		return err
	}
	return checkRootSize(digestPrefix+digest, virtual, r.RootSize)
}

func checkRootSize(name string, virtual, rootSize int64) error {
	if virtual > rootSize {
		return fmt.Errorf("the image %s needs a disk of at least %s, and root_size is %s", name, human(virtual), human(rootSize))
	}
	return nil
}

// promise keeps the space for the disk of a VM while its image comes. So the image
// does not take it, and a VM without space learns it before the load.
func (s *Store) promise(r *ImageRequest, p *pool) (done func(), _ error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.admitDisk(p, r.Owner, r.RootSize); err != nil {
		return nil, err
	}
	w := &promise{pool: p, owner: r.Owner, size: r.RootSize}
	s.promises[w] = struct{}{}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.promises, w)
	}, nil
}

// join adds a caller to the load of an image, or begins one. The load is nil if the
// image came meanwhile. The owner holds it then.
func (s *Store) join(owner, digest string, src *structs.VMImageSource) (*load, *waiter, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, errClosed
	}
	if found, err := s.hold(owner, digest); err != nil || found {
		return nil, nil, err
	}
	l := s.loads[digest]
	if l == nil {
		ctx, cancel := context.WithCancel(s.ctx)
		l = &load{
			digest: digest, src: *src, ctx: ctx, cancel: cancel,
			waiters: map[*waiter]struct{}{},
			status:  status{text: "loading the image " + src.Name},
			changed: make(chan struct{}),
		}
		s.loads[digest] = l
		s.work.Go(func() { s.run(l) })
	}
	w := &waiter{owner: owner}
	l.waiters[w] = struct{}{}
	return l, w, nil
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
		select {
		case <-changed:
		case <-ctx.Done():
			return false, ctx.Err()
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
// Nothing reads the file before its digest is right.
func (s *Store) loadImage(l *load) error {
	dir, err := s.newLoadDir()
	if err != nil {
		return err
	}
	came := &booking{pool: s.cache, path: filepath.Join(dir, "download")}
	made := &booking{pool: s.cache, path: filepath.Join(dir, "image"), isImage: true}
	defer func() {
		s.removeTmp(dir) // first the files, then their space
		s.unbook(came)
		s.unbook(made)
	}()
	if err := s.sys.step("load-made"); err != nil {
		return err
	}

	if err := s.download(l, came); err != nil {
		return err
	}
	if err := s.sys.step("loaded"); err != nil {
		return err
	}

	if err := s.convert(l, came.path, made); err != nil {
		return err
	}
	if err := s.sys.step("converted"); err != nil {
		return err
	}
	if err := s.giveToGroup(made.path); err != nil {
		return err
	}
	if err := s.sys.step("image-ready"); err != nil {
		return err
	}

	if err := s.nameImage(l, made); err != nil {
		return err
	}
	return errors.Join(file.SyncDir(s.cache.dir(imagesDir)), s.sys.step("image-named"))
}

func (s *Store) newLoadDir() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.cache.check(); err != nil {
		return "", err
	}
	return os.MkdirTemp(s.cache.dir(tmpDir), "load-")
}

// convert makes the disk of the cache. Nothing of the header of a stranger is in it.
func (s *Store) convert(l *load, from string, made *booking) error {
	virtual, err := s.format.Inspect(l.ctx, from, l.src.Format)
	if err != nil {
		return err
	}
	s.update(l, func(now *status) {
		now.virtual = virtual
		now.text = "converting the image " + l.src.Name
	})

	// A small file can become a disk of any size. So it gets the space that a full
	// disk needs, or what the pool can spare if that is less: most images are mostly
	// empty. The space is taken while it runs, so that two of them do not get the
	// same.
	if err := s.book(made, 1, fullDisk(virtual)); err != nil {
		return err
	}
	err = s.format.Convert(l.ctx, from, l.src.Format, made.path, made.bytes)
	if err != nil && made.short != nil && l.ctx.Err() == nil {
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

// giveToGroup lets the user of the VMs read an image, and nothing more. The agent
// stays its owner. The image is on the disk with its rights then.
func (s *Store) giveToGroup(path string) error {
	if s.imageGroup < 0 {
		return nil
	}
	image, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	// The group first, or another one could read it for a moment.
	err = image.Chown(-1, s.imageGroup)
	if err == nil {
		err = image.Chmod(0o640)
	}
	if err == nil {
		err = image.Sync()
	}
	return errors.Join(err, image.Close())
}

// nameImage gives a complete image its name, and all that wait for it hold it.
func (s *Store) nameImage(l *load, made *booking) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := l.ctx.Err(); err != nil {
		return err
	}
	if err := s.cache.check(); err != nil {
		return err
	}
	if err := os.Rename(made.path, s.imagePath(l.digest)); err != nil {
		return err
	}
	delete(s.bookings, made)
	for w := range l.waiters {
		s.holds[w.owner] = l.digest
	}
	return nil
}
